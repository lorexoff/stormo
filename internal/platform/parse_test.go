package platform

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

func sample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fakeRoot(t *testing.T) string {
	t.Helper()
	old := sysRoot
	sysRoot = t.TempDir()
	t.Cleanup(func() { sysRoot = old })
	return sysRoot
}

func TestParseMeminfo(t *testing.T) {
	data := sample(t, "meminfo")
	if got, err := parseMeminfo(data, "MemAvailable"); err != nil || got != 8192000000 {
		t.Fatalf("available %d %v", got, err)
	}
	if got, err := parseMeminfo(data, "MemTotal"); err != nil || got != 16384000000 {
		t.Fatalf("total %d %v", got, err)
	}
	if _, err := parseMeminfo([]byte("MemTotal: 1 kB\n"), "MemAvailable"); err == nil {
		t.Fatal("missing field accepted")
	}
}

func TestParseLoadavg(t *testing.T) {
	if got, err := parseLoadavg("1.25 0.80 0.60 2/900 1234"); err != nil || got != 1.25 {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := parseLoadavg("{ 2.50 0.80 0.60 }\n"); err != nil || got != 2.5 {
		t.Fatalf("sysctl form: %v %v", got, err)
	}
	if _, err := parseLoadavg(""); err == nil {
		t.Fatal("empty accepted")
	}
}

func TestParseVMStatCountsSpeculativePages(t *testing.T) {
	got, err := parseVMStat(string(sample(t, "vm_stat")))
	if err != nil || got != (1000+200+30)*16384 {
		t.Fatalf("%d %v", got, err)
	}
	for _, partial := range []string{"", "Pages free: 1.\n", "Pages inactive: 1.\n", "Pages speculative: 1.\n"} {
		if _, err := parseVMStat(partial); err == nil {
			t.Fatalf("%q accepted", partial)
		}
	}
}

func TestProcReadersUseRoot(t *testing.T) {
	root := fakeRoot(t)
	if _, err := procMeminfo("MemTotal"); err == nil {
		t.Fatal("missing meminfo accepted")
	}
	put(t, filepath.Join(root, "proc/meminfo"), string(sample(t, "meminfo")))
	put(t, filepath.Join(root, "proc/loadavg"), "1.25 0.80 0.60 2/900 1234\n")
	if got, err := procMeminfo("MemAvailable"); err != nil || got != 8192000000 {
		t.Fatalf("%d %v", got, err)
	}
	if got, err := procLoadavg(); err != nil || got != 1.25 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestPowerSupply(t *testing.T) {
	for _, tc := range []struct {
		name     string
		supplies map[string][2]string // type, online
		onAC     bool
		issues   []string
	}{
		{"mains offline", map[string][2]string{"AC": {"Mains", "0"}}, false, []string{"running on battery"}},
		{"mains online", map[string][2]string{"AC": {"Mains", "1"}}, true, nil},
		{"one of two online", map[string][2]string{"AC0": {"Mains", "0"}, "AC1": {"Mains", "1"}}, true, nil},
		{"no supplies", nil, true, nil},
		{"battery only", map[string][2]string{"hidpp_battery_0": {"Battery", "1"}}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fakeRoot(t)
			for name, s := range tc.supplies {
				dir := filepath.Join(root, "sys/class/power_supply", name)
				put(t, filepath.Join(dir, "type"), s[0]+"\n")
				put(t, filepath.Join(dir, "online"), s[1]+"\n")
			}
			onAC, issues, err := sysfsPower()
			if err != nil || onAC != tc.onAC || !slices.Equal(issues, tc.issues) {
				t.Fatalf("%v %v %v", onAC, issues, err)
			}
		})
	}
}

func TestPowerSupplyUnreadableIsAnError(t *testing.T) {
	root := fakeRoot(t)
	put(t, filepath.Join(root, "sys/class/power_supply/AC/type"), "Mains\n")
	if _, _, err := sysfsPower(); err == nil {
		t.Fatal("unreadable state accepted")
	}
}

func TestParsePmset(t *testing.T) {
	safe := string(sample(t, "pmset-custom"))
	for _, tc := range []struct {
		name, custom, status string
		want                 []string
	}{
		{"safe", safe, " SleepDisabled 1\n", nil},
		{"sleep on AC", "AC Power:\n sleep 10\n standby 0\n powernap 0\n disksleep 0\n", " SleepDisabled 1\n", []string{"sleeps by itself on mains power after 10 min"}},
		{"what stops no job", "AC Power:\n sleep 0\n standby 1\n powernap 1\n disksleep 10\n", " SleepDisabled 1\n", nil},
		{"battery section ignored", "AC Power:\n sleep 0\nBattery Power:\n sleep 1\n", " SleepDisabled 1\n", nil},
		{"lid sleep", safe, " womp 1\n", []string{"closing the lid puts the node to sleep"}},
	} {
		if got := parsePmset(tc.custom, tc.status); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestParseSimctlOffersOnlyFreeSimulators(t *testing.T) {
	if got := parseSimctl(sample(t, "simctl.json")); !slices.Equal(got, []string{"ios-simulator"}) {
		t.Fatalf("free simulator missing: %v", got)
	}
	booted := `{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"state":"Booted","isAvailable":true}]}}`
	if got := parseSimctl([]byte(booted)); got != nil {
		t.Fatalf("booted simulator offered: %v", got)
	}
	watch := `{"devices":{"com.apple.CoreSimulator.SimRuntime.watchOS-27-0":[{"state":"Shutdown","isAvailable":true}]}}`
	if got := parseSimctl([]byte(watch)); got != nil {
		t.Fatalf("watch offered as iOS simulator: %v", got)
	}
}

func TestProcGroupDirs(t *testing.T) {
	root := fakeRoot(t)
	for pid, p := range map[string]struct{ stat, cwd string }{
		"10": {"10 (sh) S 1 10 10 0", "/lane/src"},
		"11": {"11 (a) 5 (b)) S 1 10 10 0", "/lane/src/sub (deleted)"},
		"12": {"12 (other) S 1 12 10 0", "/elsewhere"},
		"13": {"13 (closed) S 1 10 10 0", ""}, // of another user: not readable
	} {
		dir := filepath.Join(root, "proc", pid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, "stat"), []byte(p.stat), 0o600)
		if p.cwd != "" {
			os.Symlink(p.cwd, filepath.Join(dir, "cwd"))
		}
	}
	os.MkdirAll(filepath.Join(root, "proc", "sys"), 0o700)
	got := procGroupDirs(10)
	slices.Sort(got)
	if !slices.Equal(got, []string{"/lane/src", "/lane/src/sub (deleted)"}) {
		t.Fatalf("got %q", got)
	}
}

// A laptop whose adapter is not listed as mains, as with some USB
// chargers, is on battery when its battery says so. The battery of a mouse is not
// that of the machine.
func TestBatteryThatDischarges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		supplies map[string]map[string]string
		onAC     bool
	}{
		{"laptop", map[string]map[string]string{"BAT0": {"type": "Battery", "status": "Discharging", "scope": "System"}}, false},
		{"without a scope", map[string]map[string]string{"BAT0": {"type": "Battery", "status": "Discharging"}}, false},
		{"one of two", map[string]map[string]string{"BAT0": {"type": "Battery", "status": "Unknown"}, "BAT1": {"type": "Battery", "status": "Discharging"}}, false},
		{"charging", map[string]map[string]string{"BAT0": {"type": "Battery", "status": "Charging"}}, true},
		{"full", map[string]map[string]string{"BAT0": {"type": "Battery", "status": "Full"}}, true},
		{"mouse", map[string]map[string]string{"hidpp_battery_0": {"type": "Battery", "status": "Discharging", "scope": "Device"}}, true},
		{"mains online, weak", map[string]map[string]string{"AC": {"type": "Mains", "online": "1"}, "BAT0": {"type": "Battery", "status": "Discharging"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fakeRoot(t)
			for name, values := range tc.supplies {
				for file, value := range values {
					put(t, filepath.Join(root, "sys/class/power_supply", name, file), value+"\n")
				}
			}
			onAC, issues, err := sysfsPower()
			if err != nil || onAC != tc.onAC || (len(issues) == 0) != tc.onAC {
				t.Fatalf("%v %v %v", onAC, issues, err)
			}
		})
	}
}

func TestProcGroupEnded(t *testing.T) {
	stat := func(state, group, threads string) string {
		return "1 (a) Z (b)) " + state + " 1 " + group + " 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 " + threads + " 0 987 0 0"
	}
	for name, c := range map[string]struct {
		stats []string
		want  bool
	}{
		"nothing there, or not readable": {nil, false},
		"only another group":             {[]string{stat("Z", "11", "1")}, false},
		"one that has ended":             {[]string{stat("Z", "10", "1")}, true},
		"ended, threads counted as 0":    {[]string{stat("X", "10", "0")}, true},
		"one still runs":                 {[]string{stat("Z", "10", "1"), stat("S", "10", "1")}, false},
		"the first thread ended":         {[]string{stat("Z", "10", "3")}, false},
		"cut short":                      {[]string{"1 (a) Z 1 10"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := fakeRoot(t)
			for i, s := range c.stats {
				put(t, filepath.Join(root, "proc", strconv.Itoa(20+i), "stat"), s)
			}
			if got := procGroupEnded(10); got != c.want {
				t.Errorf("got %v", got)
			}
		})
	}
}
