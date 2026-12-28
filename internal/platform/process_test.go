package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProcessStart(t *testing.T) {
	start := func() (int, string) {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		s, err := ProcessStart(cmd.Process.Pid)
		if err != nil || s == "" {
			t.Fatalf("%q, %v", s, err)
		}
		return cmd.Process.Pid, s
	}
	pid, first := start()
	time.Sleep(20 * time.Millisecond) // Linux counts hundredths of a second
	if _, second := start(); first == second {
		t.Errorf("two processes with the same start %s", first)
	}
	if again, err := ProcessStart(pid); err != nil || again != first {
		t.Errorf("%q, then %q, %v", first, again, err)
	}

	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	if s, err := ProcessStart(gone.Process.Pid); err == nil {
		t.Errorf("a process that ended has a start: %q", s)
	}
}

func TestStartTicks(t *testing.T) {
	const stat = "42 (a) b (c)) S 1 42 42 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 987654 8192 100 18446744073709551615"
	if got, err := startTicks(stat); err != nil || got != "987654" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"", "42 (a) S 1"} {
		if got, err := startTicks(bad); err == nil {
			t.Errorf("%q: got %q", bad, got)
		}
	}
}

func TestEndGroupOfNothingIsImmediate(t *testing.T) {
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if !EndGroup(cmd.Process.Pid) || time.Since(start) > 100*time.Millisecond {
		t.Errorf("took %s", time.Since(start))
	}
	// These would reach other programs.
	for _, pgid := range []int{-1, 0, 1} {
		if signalGroup(pgid, 0) {
			t.Errorf("group %d can be signalled", pgid)
		}
	}
	if !GroupAlive(syscall.Getpgrp()) {
		t.Error("the group of this test is not alive")
	}
}

// On Linux, EPERM comes from living processes of another user. On
// macOS it also comes from a group that has ended.
func TestSignalAnswers(t *testing.T) {
	for _, c := range []struct {
		goos string
		err  error
		want bool
	}{
		{"linux", nil, true}, {"darwin", nil, true},
		{"linux", syscall.EPERM, true}, {"darwin", syscall.EPERM, false},
		{"linux", syscall.ESRCH, false}, {"darwin", syscall.ESRCH, false},
	} {
		if got := groupThere(c.goos, c.err); got != c.want {
			t.Errorf("%s, %v: %v", c.goos, c.err, got)
		}
	}
}

// A process that has ended keeps its number until its parent collects it. In a
// container whose first process collects nothing, that is for ever.
func TestAnEndedProcessIsNotAlive(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Wait() }) // only now
	pid := cmd.Process.Pid
	start, err := ProcessStart(pid)
	if err != nil {
		t.Fatal(err)
	}
	if !GroupAlive(pid) {
		t.Fatal("a running group is not alive")
	}
	began := time.Now()
	if !EndGroup(pid) || !EndProcess(pid, start) || time.Since(began) > time.Second {
		t.Errorf("after %s the group is alive: %v", time.Since(began), GroupAlive(pid))
	}
}

// On macOS signals no longer reach a group whose processes are in their exit, and
// they are still there: who was told that a job is over found it.
func TestEndGroupWaitsForTheExit(t *testing.T) {
	for range 200 { // without the wait about one in a hundred is found
		file := filepath.Join(t.TempDir(), "pid")
		cmd := exec.Command("sh", "-c", "sleep 300 & echo $! >"+file+".tmp; mv "+file+".tmp "+file+"; wait")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := 0
		for end := time.Now().Add(10 * time.Second); pid == 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
			b, _ := os.ReadFile(file)
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if !EndGroup(cmd.Process.Pid) || pid == 0 {
			t.Fatalf("process %d of group %d was not ended", pid, cmd.Process.Pid)
		}
		if syscall.Kill(pid, 0) == nil && !processEnded(pid) {
			// It can have ended for good between the two questions.
			if _, err := ProcessStart(pid); err == nil {
				t.Fatalf("process %d is still there", pid)
			}
		}
		_ = cmd.Wait()
	}
}
