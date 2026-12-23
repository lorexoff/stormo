package services

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A Ctrl-C goes to the process group of the terminal, so docker has its own.
func TestDockerRunsInItsOwnProcessGroup(t *testing.T) {
	fakeDocker(t, "/bin/ps -o pgid= -p $$\n")
	out, err := compose(t.Context(), nil, "/", "ls")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := strconv.Atoi(strings.TrimSpace(string(out))); got == syscall.Getpgrp() {
		t.Fatalf("docker runs in the group of stormo, %d", got)
	}
}

// At the limit the whole group goes, the plugin compose too.
func TestHungDockerIsKilledAsAGroup(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	fakeDocker(t, "sleep 20 & echo $! > "+pid+"\nwait\n")
	shortLimits(t)
	downTimeout = time.Second // the fake has to start its child first
	r := &Running{project: "stormo-1"}
	ctx := context.WithoutCancel(t.Context())
	if err := within(t, 5*time.Second, func() error { return r.Down(ctx) }); err == nil {
		t.Fatal("a hung docker reported success")
	}
	b, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	child, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for end := time.Now().Add(3 * time.Second); syscall.Kill(child, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			_ = syscall.Kill(child, syscall.SIGKILL)
			t.Fatal("the child of docker survived")
		}
	}
}
