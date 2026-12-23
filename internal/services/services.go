// Package services runs a job's containers as a private Compose project.
package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/platform"
)

const settleAttempts = 60

// Limits on docker, which may hang. Tests lower them.
var (
	downTimeout = 60 * time.Second // removing a project
	pipeDelay   = 5 * time.Second  // a child keeps the output open after docker ended
)

// jobID is a job of the coordinator, localID a run without it, which no agent knows
// about.
var (
	jobID   = regexp.MustCompile(`^[0-9]+$`)
	localID = regexp.MustCompile(`^local-[0-9]+$`)
)

var placeholder = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_-]+)\.([a-zA-Z0-9_-]+)\s*\}\}`)

// Running is a started project. A nil Running means the job has no services.
type Running struct {
	project string
	file    string
	env     []string // of every docker command, besides what a job inherits
	ports   map[string]string
}

func compose(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	return docker(ctx, env, dir, append([]string{"compose"}, args...)...)
}

func docker(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // G204: fixed binary, arguments built here without a shell
	cmd.Dir = dir
	// Compose would read COMPOSE_FILE where no file is given.
	cmd.Env = slices.DeleteFunc(append(platform.JobEnv(os.Environ()), env...), func(v string) bool { return strings.HasPrefix(v, "COMPOSE_FILE=") })
	cmd.Env = append(cmd.Env, "PWD="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = pipeDelay
	// A group of its own: a Ctrl-C in the terminal must not stop a cleanup, and
	// at a limit the compose plugin goes with docker.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := cmd.Output()
	// ErrWaitDelay: it exited 0 and left a child holding the output.
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, fmt.Errorf("docker %s %s: %w: %s", args[0], args[1], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Up starts the named services and waits for their healthchecks. Host ports are
// random, so jobs never collide with each other or with a dev stack. workDir is
// the folder that holds every workspace of who runs the job: it owns the project.
//
// The services file can use the variables of env, the job's own, but not those
// with the port of a service, which is not known yet. Secrets must not be there.
func Up(ctx context.Context, workDir, jobID, dir string, s *config.Services, names []string, env map[string]string) (*Running, error) {
	if len(names) == 0 {
		return nil, nil
	}
	project, err := projectName(workDir, jobID)
	if err != nil {
		return nil, err
	}
	r := &Running{project: project, file: filepath.Join(dir, s.Compose)}
	for k, v := range env {
		if !placeholder.MatchString(v) {
			r.env = append(r.env, k+"="+v)
		}
	}
	// Rendered for exactly the services about to start.
	check := append([]string{"-p", r.project, "-f", r.file, "config", "--format", "json"}, names...)
	declared, err := compose(ctx, r.env, dir, check...)
	if err != nil {
		return nil, err
	}
	if err := checkConfig(declared, r.project); err != nil {
		return nil, err
	}
	if err := checkData(declared, dir, r.file); err != nil {
		return nil, err
	}
	// An attempt of this job may have been killed here: starting on what it left
	// would keep its data.
	if err := r.clean(ctx); err != nil {
		return nil, fmt.Errorf("remove what an earlier attempt left: %w", err)
	}
	args := append([]string{"-p", r.project, "-f", r.file, "up", "-d", "--wait"}, names...)
	_, upErr := compose(ctx, r.env, dir, args...)
	state, err := r.state(ctx, dir)
	// `up --wait` also fails on a one-shot service that completed, so its exit
	// code alone says nothing: what matters is the state containers reached.
	if err == nil && upErr != nil {
		if settled(state) != nil {
			err = upErr
		}
	}
	if err == nil {
		r.ports, err = parsePorts(state)
	}
	if err != nil {
		return nil, errors.Join(err, r.Down(context.WithoutCancel(ctx)))
	}
	return r, nil
}

// state waits for containers to settle, such as a client that started before
// its server, and returns the project's final state.
func (r *Running) state(ctx context.Context, dir string) ([]byte, error) {
	for range settleAttempts {
		out, err := compose(ctx, r.env, dir, "-p", r.project, "-f", r.file, "ps", "-a", "--format", "json")
		if err != nil {
			return nil, err
		}
		if !pending(out) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil, errors.New("services did not settle")
}

// pending reports containers that have not reached a final state yet. `up
// --wait` gives up early when a one-shot service exits, so it cannot be trusted
// to have waited for the others.
func pending(out []byte) bool {
	list, err := parseContainers(out)
	if err != nil {
		return false
	}
	for _, c := range list {
		if c.State == "restarting" || c.Health == "starting" {
			return true
		}
	}
	return false
}

type container struct {
	Service    string
	State      string
	Health     string
	ExitCode   int
	Publishers []publisher
}

type publisher struct {
	URL           string
	TargetPort    int
	PublishedPort int
}

// parseContainers reads `compose ps --format json`, which prints one object per
// line or a single array depending on the Compose version.
func parseContainers(out []byte) ([]container, error) {
	var list []container
	if bytes.HasPrefix(bytes.TrimSpace(out), []byte("[")) {
		return list, json.Unmarshal(out, &list)
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var c container
		if err := json.Unmarshal(line, &c); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, nil
}

func settled(out []byte) error {
	list, err := parseContainers(out)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return errors.New("no containers started")
	}
	for _, c := range list {
		switch {
		case c.State == "running" && c.Health != "unhealthy" && c.Health != "starting":
		case c.State == "exited" && c.ExitCode == 0:
		default:
			return fmt.Errorf("service %s: %s %s, exit code %d", c.Service, c.State, c.Health, c.ExitCode)
		}
	}
	return nil
}

// RuleError is a services file that asks for what a job cannot have: a mistake
// of the project, on every machine.
type RuleError struct{ error }

func refuse(format string, args ...any) error { return &RuleError{fmt.Errorf(format, args...)} }

// checkConfig refuses a project before anything starts or is removed if a service
// would be reachable from the network, or a network or a volume is not the job's own. parsePorts
// repeats the port check on what really started.
func checkConfig(out []byte, project string) error {
	var cfg struct {
		Services map[string]struct {
			NetworkMode string `json:"network_mode"`
			Ports       []struct {
				HostIP string `json:"host_ip"`
				Target int    `json:"target"`
			} `json:"ports"`
		} `json:"services"`
		Networks map[string]struct {
			Name     string `json:"name"`
			Driver   string `json:"driver"`
			External bool   `json:"external"`
		} `json:"networks"`
		Volumes map[string]struct {
			Name     string `json:"name"`
			External bool   `json:"external"`
		} `json:"volumes"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return err
	}
	for name, s := range cfg.Services {
		mode := s.NetworkMode
		if mode != "" && mode != "bridge" && mode != "none" && !strings.HasPrefix(mode, "service:") {
			return refuse("service %s uses network_mode %s: not allowed in %s", name, mode, config.ServicesFile)
		}
		for _, p := range s.Ports {
			if !loopback(p.HostIP) {
				return refuse("service %s publishes port %d on %q: bind it to 127.0.0.1 in %s",
					name, p.Target, p.HostIP, config.ServicesFile)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Networks)) {
		n := cfg.Networks[name]
		if n.Driver != "" && n.Driver != "bridge" {
			return refuse("network %s in %s uses the driver %s: remove driver: because a job can only have a bridge",
				name, config.ServicesFile, n.Driver)
		}
		if err := checkOwn("network", name, n.Name, n.External, project); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Volumes)) {
		v := cfg.Volumes[name]
		if err := checkOwn("volume", name, v.Name, v.External, project); err != nil {
			return err
		}
	}
	return nil
}

// checkOwn refuses a network or a volume that is not the job's own. A network
// of the user's stack would connect the job to it. The user's stack would adopt
// a volume that a job created under a name they share, and the next cleanup of
// the job would delete the user's data.
func checkOwn(kind, name, resolved string, external bool, project string) error {
	if external {
		return refuse("%s %s in %s is external: remove external: so that each job gets its own", kind, name, config.ServicesFile)
	}
	if !strings.HasPrefix(resolved, project+"_") {
		return refuse("%s %s in %s is called %q, which others can use too: remove name: so that each job gets its own",
			kind, name, config.ServicesFile, resolved)
	}
	return nil
}

func loopback(ip string) bool { return ip == "127.0.0.1" || ip == "::1" }

// parsePorts returns each service's host port. A service with several ports
// exposes its lowest target port.
func parsePorts(out []byte) (map[string]string, error) {
	list, err := parseContainers(out)
	if err != nil {
		return nil, err
	}
	ports := map[string]string{}
	for _, c := range list {
		lowest := 0
		for _, p := range c.Publishers {
			if p.PublishedPort == 0 {
				continue
			}
			// Test databases have known passwords: they must not reach the LAN.
			if !loopback(p.URL) {
				return nil, refuse("service %s publishes port %d on %q: bind it to 127.0.0.1 in %s",
					c.Service, p.TargetPort, p.URL, config.ServicesFile)
			}
			if lowest == 0 || p.TargetPort < lowest {
				lowest = p.TargetPort
				ports[c.Service] = strconv.Itoa(p.PublishedPort)
			}
		}
	}
	return ports, nil
}

// Expand fills {{service.port}} placeholders in env.
func (r *Running) Expand(env map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(env))
	for key, value := range env {
		var missing error
		out[key] = placeholder.ReplaceAllStringFunc(value, func(m string) string {
			parts := placeholder.FindStringSubmatch(m)
			if parts[2] != "port" {
				missing = fmt.Errorf("env %s: unknown field %s", key, m)
				return m
			}
			if r == nil || r.ports[parts[1]] == "" {
				missing = fmt.Errorf("env %s: service %s exposes no port", key, parts[1])
				return m
			}
			return r.ports[parts[1]]
		})
		if missing != nil {
			return nil, missing
		}
	}
	return out, nil
}

// LeftoverError means that a project could not be removed: nothing else will.
type LeftoverError struct {
	Project string
	Err     error
}

func (e *LeftoverError) Error() string {
	// From the root directory, for the reason given at remove.
	return fmt.Sprintf("containers and volumes of %s may be left behind (%v); remove them with: cd / && docker compose -p %s down -v --remove-orphans",
		e.Project, e.Err, e.Project)
}

func (e *LeftoverError) Unwrap() error { return e.Err }

// Down removes containers and volumes, and gives up after a minute. Its error is
// a *LeftoverError. Callers pass
// a context that survives the job's cancellation, or the cleanup would not run.
func (r *Running) Down(ctx context.Context) error {
	if r == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, downTimeout)
	defer cancel()
	if err := remove(ctx, r.env, r.project); err != nil {
		return &LeftoverError{Project: r.project, Err: err}
	}
	return nil
}

// clean removes what the project owns, also volumes without a container, which
// remove may not find.
func (r *Running) clean(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, downTimeout)
	defer cancel()
	if err := remove(ctx, r.env, r.project); err != nil {
		return err
	}
	out, err := docker(ctx, r.env, "/", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+r.project)
	if err != nil {
		return err
	}
	volumes := strings.Fields(string(out))
	if len(volumes) == 0 {
		return nil
	}
	_, err = docker(ctx, r.env, "/", append([]string{"volume", "rm"}, volumes...)...)
	return err
}

// remove deletes the containers, networks and volumes of a Compose project.
//
// No removal in this package may take a name from a services file: a volume with
// a fixed name can belong to the user's own stack. Docker finds by its labels what
// the project created, and the root directory has no file for it to pick up.
func remove(ctx context.Context, env []string, project string) error {
	_, err := compose(ctx, env, "/", "-p", project, "down", "-v", "--remove-orphans", "--timeout", "5")
	return err
}

// orphans returns the projects of the jobs that are gone, among those whose name
// begins with own.
func orphans(listed []byte, own string, gone func(jobID string) bool) ([]string, error) {
	var projects []struct{ Name string }
	if err := json.Unmarshal(listed, &projects); err != nil {
		return nil, err
	}
	var out []string
	for _, p := range projects {
		if id, ok := strings.CutPrefix(p.Name, own); ok && gone(id) {
			out = append(out, p.Name)
		}
	}
	return out, nil
}

// PruneOrphans removes the projects of the agent that works in workDir whose job no
// longer runs.
func PruneOrphans(ctx context.Context, workDir string, active map[string]bool) error {
	return prune(ctx, workDir, func(id string) bool { return jobID.MatchString(id) && !active[id] })
}

// PruneLocal removes the projects of runs without the coordinator, in workDir, that
// dead reports. Its error is or holds a *LeftoverError if some could not be removed.
func PruneLocal(ctx context.Context, workDir string, dead func(jobID string) bool) error {
	ctx, cancel := context.WithTimeout(ctx, downTimeout)
	defer cancel()
	return prune(ctx, workDir, func(id string) bool { return localID.MatchString(id) && dead(id) })
}

func prune(ctx context.Context, workDir string, gone func(jobID string) bool) error {
	own, err := projectName(workDir, "")
	if err != nil {
		return err
	}
	out, err := compose(ctx, nil, "/", "ls", "-a", "--format", "json")
	if err != nil {
		return err
	}
	names, err := orphans(out, own, gone)
	if err != nil {
		return err
	}
	for _, name := range names {
		if removeErr := remove(ctx, nil, name); removeErr != nil {
			err = errors.Join(err, &LeftoverError{Project: name, Err: removeErr})
		}
	}
	return err
}
