package platform

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The parsers and the /proc and /sys readers have no build tags, so the Linux
// ones are tested on macOS too.

// sysRoot is where /proc and /sys are read from. Tests replace it.
var sysRoot = "/"

func readSys(path string) (string, error) {
	b, err := os.ReadFile(filepath.Join(sysRoot, path)) //nolint:gosec // G304: fixed kernel files
	return string(b), err
}

// parseMeminfo returns one field of /proc/meminfo in bytes.
func parseMeminfo(data []byte, field string) (uint64, error) {
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == field+":" {
			kb, err := strconv.ParseUint(f[1], 10, 64)
			return kb * 1024, err
		}
	}
	return 0, fmt.Errorf("no %s in meminfo", field)
}

func procMeminfo(field string) (uint64, error) {
	data, err := readSys("proc/meminfo")
	if err != nil {
		return 0, err
	}
	return parseMeminfo([]byte(data), field)
}

// parseLoadavg returns the one minute load, from /proc/loadavg or from the
// braced form of `sysctl vm.loadavg`.
func parseLoadavg(s string) (float64, error) {
	f := strings.Fields(strings.Trim(strings.TrimSpace(s), "{}"))
	if len(f) == 0 {
		return 0, errors.New("empty load average")
	}
	return strconv.ParseFloat(f[0], 64)
}

func procLoadavg() (float64, error) {
	data, err := readSys("proc/loadavg")
	if err != nil {
		return 0, err
	}
	return parseLoadavg(data)
}

// parseVMStat returns the memory macOS can hand out: free, inactive and
// speculative pages.
func parseVMStat(out string) (uint64, error) {
	var pages, size uint64 = 0, 4096
	seen := map[string]bool{}
	for line := range strings.Lines(out) {
		if _, rest, ok := strings.Cut(line, "page size of "); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				if n, err := strconv.ParseUint(f[0], 10, 64); err == nil {
					size = n
				}
			}
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || (key != "Pages free" && key != "Pages inactive" && key != "Pages speculative") {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("vm_stat %s: %w", key, err)
		}
		pages += n
		seen[key] = true
	}
	if !seen["Pages free"] || !seen["Pages inactive"] {
		return 0, errors.New("no free or inactive page count in vm_stat")
	}
	return pages * size, nil
}

// sysfsPower reports a machine on battery when no mains supply is online and
// either it lists one, or a battery of its own is discharging: a laptop can list
// its charger as USB. A desktop has neither.
func sysfsPower() (onAC bool, issues []string, err error) {
	const dir = "sys/class/power_supply"
	entries, err := os.ReadDir(filepath.Join(sysRoot, dir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, nil, err
	}
	mains, discharging := false, false
	for _, e := range entries {
		kind, err := readSys(filepath.Join(dir, e.Name(), "type"))
		if err != nil {
			return false, nil, err
		}
		if strings.TrimSpace(kind) == "Battery" {
			// Not every battery has these. That of a mouse has the scope "Device".
			status, _ := readSys(filepath.Join(dir, e.Name(), "status"))
			scope, _ := readSys(filepath.Join(dir, e.Name(), "scope"))
			discharging = discharging || strings.TrimSpace(status) == "Discharging" && strings.TrimSpace(scope) != "Device"
			continue
		}
		if strings.TrimSpace(kind) != "Mains" {
			continue
		}
		online, err := readSys(filepath.Join(dir, e.Name(), "online"))
		if err != nil {
			return false, nil, err
		}
		if strings.TrimSpace(online) != "0" {
			return true, nil, nil
		}
		mains = true
	}
	if mains || discharging {
		return false, []string{"running on battery"}, nil
	}
	return true, nil, nil
}

// parsePmset checks that on mains power the node does not sleep by itself, and that
// closing the lid keeps it awake. The other settings of energy stop no job. status
// is the output of `pmset -g`, custom of `pmset -g custom`.
func parsePmset(custom, status string) []string {
	var issues []string
	ac := false
	scanner := bufio.NewScanner(strings.NewReader(custom))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasSuffix(line, "Power:") {
			ac = strings.HasPrefix(line, "AC")
			continue
		}
		fields := strings.Fields(line)
		if ac && len(fields) == 2 && fields[0] == "sleep" && fields[1] != "0" {
			issues = append(issues, "sleeps by itself on mains power after "+fields[1]+" min")
		}
	}
	lidSafe := false
	for line := range strings.Lines(status) {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "SleepDisabled" {
			n, err := strconv.Atoi(fields[1])
			lidSafe = err == nil && n == 1
		}
	}
	if !lidSafe {
		issues = append(issues, "closing the lid puts the node to sleep")
	}
	return issues
}

// parseSimctl offers the simulator only if one is free: a booted device may be
// in use by a session Stormo knows nothing about.
func parseSimctl(out []byte) []string {
	var list struct {
		Devices map[string][]struct {
			State       string `json:"state"`
			IsAvailable bool   `json:"isAvailable"`
		} `json:"devices"`
	}
	if json.Unmarshal(out, &list) != nil {
		return nil
	}
	for runtime, devices := range list.Devices {
		if !strings.Contains(runtime, ".SimRuntime.iOS-") {
			continue
		}
		for _, d := range devices {
			if d.IsAvailable && d.State == "Shutdown" {
				return []string{"ios-simulator"}
			}
		}
	}
	return nil
}

// statFields splits what /proc says of a process, from field 3 on: the name
// before it can hold anything.
func statFields(stat string) []string { return strings.Fields(stat[strings.LastIndex(stat, ")")+1:]) }

// startTicks reads field 22 of /proc/<pid>/stat. The second field is the name
// of the program, in parentheses, and may hold spaces and parentheses.
func startTicks(stat string) (string, error) {
	fields := statFields(stat)
	if len(fields) < 20 {
		return "", errors.New("no start time in /proc stat")
	}
	return fields[19], nil
}

// procGroup returns, for each process of a group, its folder in /proc and its
// stat from field 3 on.
func procGroup(pgid int) map[string][]string {
	proc := filepath.Join(sysRoot, "proc")
	entries, _ := os.ReadDir(proc) // without /proc there is no answer
	group := map[string][]string{}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		stat, err := readSys(filepath.Join("proc", e.Name(), "stat"))
		if err != nil {
			continue // it has ended
		}
		if fields := statFields(stat); len(fields) >= 3 && fields[2] == strconv.Itoa(pgid) { // field 5
			group[filepath.Join(proc, e.Name())] = fields
		}
	}
	return group
}

// procGroupDirs returns the working directories of the processes of a group,
// without those that cannot be read.
func procGroupDirs(pgid int) []string {
	var dirs []string
	for folder := range procGroup(pgid) {
		if dir, err := os.Readlink(filepath.Join(folder, "cwd")); err == nil {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// procGroupEnded reports whether all that is left of a group are processes that
// have ended. Their numbers stay until somebody collects them: in a container
// whose first process does not, for ever. Without an answer it is false.
func procGroupEnded(pgid int) bool {
	group := procGroup(pgid)
	for _, fields := range group {
		if !statEnded(fields) {
			return false
		}
	}
	return len(group) > 0
}

// statEnded reads the state, field 3, and the number of threads, field 20: the
// first thread can end before the others.
func statEnded(fields []string) bool {
	if len(fields) < 18 || fields[0] != "Z" && fields[0] != "X" {
		return false
	}
	threads, err := strconv.Atoi(fields[17])
	return err == nil && threads <= 1
}
