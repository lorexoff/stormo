package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Run from a git hook, a job must not inherit the repository of the hook:
// its own git commands would write there. PWD is the folder of each command.
func TestJobsDoNotInheritGitVariables(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	victim := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", victim, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return string(out)
	}
	git("init", "-q")
	git("commit", "-qm", "user", "--allow-empty")
	t.Setenv("GIT_DIR", filepath.Join(victim, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(victim, ".git", "index"))
	t.Setenv("GIT_WORK_TREE", victim)
	t.Setenv("PWD", victim)

	// The variables set for the fixture itself are unset in its own shell.
	show := `echo "$0 git=[$(env | grep -c '^GIT_')] pwd=[$PWD]"`
	fixture := `cd "$(mktemp -d)" && git init -q && touch f && git add f && ` +
		`git -c user.name=t -c user.email=t@example.com commit -qm fixture && cd .. `
	job := config.Job{Setup: "sh -c '" + strings.ReplaceAll(show, "'", `'\''`) + "' job-setup",
		Run: fixture + `&& sh -c '` + strings.ReplaceAll(show, "'", `'\''`) + `' run`, Cwd: "sub"}
	ws, req, log := request(t, files{"sub/x": "x"}, job)
	req.Setup = "sh -c '" + strings.ReplaceAll(show, "'", `'\''`) + "' setup"
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	for _, want := range []string{"setup git=[0] pwd=[" + ws.Dir() + "]", "job-setup git=[0] pwd=[" + ws.Dir() + "]", "run git=[0]"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
	}
	// git() itself obeys the variables, which point to the same repository.
	if got := git("log", "--format=%s"); got != "user\n" {
		t.Errorf("the job wrote into the user's repository: %q", got)
	}
}

func TestSuitesRunWithTheirFolderAsPWD(t *testing.T) {
	t.Setenv("GIT_DIR", "/nowhere")
	t.Setenv("PWD", "/nowhere")
	// printenv, not the shell's PWD: a shell corrects a wrong one by itself.
	fakePnpm(t, `echo "suite dir=$(printenv GIT_DIR) pwd=$(printenv PWD)"
`+reportScript)
	job := config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}}
	ws, req, log := request(t, suiteRepo(), job)
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	if want := "suite dir= pwd=" + ws.Dir() + "\n"; !strings.Contains(log.String(), want) {
		t.Errorf("missing %q in:\n%s", want, log)
	}
}

// A command sees the listed variables, what the job declares and nothing
// else; each secret goes only where it is named, and never to docker.
func TestCommandsGetOnlyWhatIsDeclared(t *testing.T) {
	bin := t.TempDir()
	noted := filepath.Join(bin, "noted")
	script := `#!/bin/sh
env | sed 's/^/docker /' >>'` + noted + `'
case "$*" in
*" config "*) echo '{}' ;;
*" ps "*) echo '{"Service":"db","State":"running","Publishers":[{"URL":"127.0.0.1","TargetPort":1,"PublishedPort":2}]}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FROM_THE_AGENT", "x")
	t.Setenv("LC_NUMERIC", "C")
	show := func(who string) string { return "env | sed 's/^/" + who + " /'" }
	job := config.Job{Setup: show("jobsetup"), Run: show("run"), Needs: config.Needs{Services: []string{"db"}},
		Env:     map[string]string{"PLAIN": "p", "PORT": "{{db.port}}", "COMPOSE_FILE": "/dev.yml"},
		Secrets: []string{"JOB_KEY"}, SetupSecrets: []string{"JOBSETUP_KEY"}, ProjectSetupSecrets: []string{"SETUP_KEY"}}
	ws, req, log := request(t, files{config.ServicesFile: "services: {db: {image: x}}\n"}, job)
	req.Setup = show("setup")
	req.Secrets = map[string]string{"JOB_KEY": "job-value", "SETUP_KEY": "setup-value", "JOBSETUP_KEY": "jobsetup-value"}
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	docker, err := os.ReadFile(noted)
	if err != nil {
		t.Fatal(err)
	}
	all := "\n" + log.String() + string(docker)
	for who, want := range map[string]string{
		"setup":    "SETUP_KEY",
		"jobsetup": "JOBSETUP_KEY JOB_KEY PLAIN PORT",
		"run":      "JOB_KEY PLAIN PORT",
		"docker":   "PLAIN",
	} {
		for _, name := range []string{"SETUP_KEY", "JOBSETUP_KEY", "JOB_KEY", "PLAIN", "PORT", "FROM_THE_AGENT"} {
			has := strings.Contains(all, "\n"+who+" "+name+"=")
			if has != strings.Contains(" "+want+" ", " "+name+" ") {
				t.Errorf("%s: %s present: %v", who, name, has)
			}
		}
		if !strings.Contains(all, "\n"+who+" LC_NUMERIC=C\n") || !strings.Contains(all, "\n"+who+" HOME=") {
			t.Errorf("%s: a listed variable is missing", who)
		}
	}
	if strings.Contains(string(docker), "COMPOSE_FILE") {
		t.Error("docker got COMPOSE_FILE")
	}
	if strings.Contains(all, "-value") {
		t.Errorf("a secret is shown:\n%s", all)
	}
}

// The same for the commands of the suites, which start in their own way.
func TestSuitesGetOnlyWhatIsDeclared(t *testing.T) {
	const show = "env | sed 's/^/suite /'\n"
	fakePnpm(t, show+reportScript)
	t.Setenv("FROM_THE_AGENT", "x")
	junit := junitJob(show + writes("a.xml", green))
	for name, job := range map[string]config.Job{
		config.SuitePnpm:  {Suite: &config.Suite{Type: config.SuitePnpm, Filter: []string{"./libs/**"}}},
		config.SuiteJUnit: junit,
	} {
		t.Run(name, func(t *testing.T) {
			job.Env = map[string]string{"PLAIN": "p"}
			job.Secrets, job.SetupSecrets, job.ProjectSetupSecrets = []string{"JOB_KEY"}, []string{"JOBSETUP_KEY"}, []string{"SETUP_KEY"}
			job.Setup = "true"
			ws, req, log := request(t, suiteRepo(), job)
			req.Setup = "true"
			req.Secrets = map[string]string{"JOB_KEY": "job-value", "SETUP_KEY": "setup-value", "JOBSETUP_KEY": "jobsetup-value"}
			if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
				t.Fatalf("got %+v\n%s", r, log)
			}
			for v, want := range map[string]bool{"JOB_KEY=***": true, "PLAIN=p": true, "CI=true": true, "SETUP_KEY": false, "JOBSETUP_KEY": false, "FROM_THE_AGENT": false} {
				if got := strings.Contains(log.String(), "suite "+v); got != want {
					t.Errorf("%s present: %v\n%s", v, got, log)
				}
			}
		})
	}
}
