package runner

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/workspace"
)

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// listen is a server that a job leaves behind.
func listen(addr string) {
	if _, err := net.Listen("tcp", addr); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("listening")
	_ = os.WriteFile("up", nil, 0o600)
	time.Sleep(time.Minute)
	os.Exit(0)
}

// detach is a daemon that leaves the group of the job and keeps its output.
func detach() {
	if _, err := syscall.Setsid(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	_ = os.WriteFile("daemon", fmt.Appendln(nil, os.Getpid()), 0o600)
	time.Sleep(time.Minute)
	os.Exit(0)
}

// leaveGroup is a command that joins the group of whoever started it, and
// ignores SIGTERM.
func leaveGroup() {
	signal.Ignore(syscall.SIGTERM)
	group, err := syscall.Getpgid(os.Getppid())
	if err == nil {
		err = syscall.Setpgid(0, group)
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	_ = os.WriteFile("left", fmt.Appendln(nil, os.Getpid()), 0o600)
	time.Sleep(20 * time.Second)
	os.Exit(0)
}

// agent runs one job in lane 0 of the current directory.
func agent(run string) {
	root, err := os.Getwd()
	var ws *workspace.Workspace
	if err == nil {
		ws, err = workspace.Open(root, "p", 0)
	}
	if err == nil {
		_, err = ws.Lock()
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	Run(context.Background(), ws, Request{JobID: "1", Job: config.Job{Run: run}, Log: io.Discard})
	os.Exit(0)
}
