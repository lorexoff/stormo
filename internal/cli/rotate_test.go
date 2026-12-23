package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRotateLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.log")
	write(t, path+".1", "older", 0o600)
	open := func(content string, mode int) *os.File {
		write(t, path, content, 0o600)
		f, err := os.OpenFile(path, mode, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	rotate := func(f *os.File) {
		if err := rotateLog(f, 10); err != nil {
			t.Fatal(err)
		}
	}
	// One condition missing: nothing happens.
	rotate(open("short", os.O_WRONLY|os.O_APPEND))
	rotate(open("long, but not appended to", os.O_WRONLY))
	if got := read(t, path); got != "long, but not appended to" || read(t, path+".1") != "older" {
		t.Errorf("touched: %q", got)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	rotate(w)

	f := open("more than ten bytes\n", os.O_WRONLY|os.O_APPEND)
	rotate(f)
	if _, err := f.WriteString("next\n"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "next\n" {
		t.Errorf("log %q", got)
	}
	if got := read(t, path+".1"); got != "more than ten bytes\n" {
		t.Errorf("log.1 %q", got)
	}
	perm(t, path+".1", 0o600)
}

// The server and the agent do it at start, on their standard error.
func TestLongRunningCommandsRotateTheirLog(t *testing.T) {
	for _, args := range [][]string{{"server", "--listen", "127.0.0.1:0"}, {"agent"}} {
		t.Run(args[0], func(t *testing.T) {
			l := newLocal(t)
			write(t, filepath.Join(l.app.Home, "agent", "config.yaml"),
				"coordinator: https://127.0.0.1:1\nfingerprint: "+fingerprint+"\ntoken: node-token\n", 0o600)
			path := filepath.Join(l.app.Home, args[0]+".log")
			write(t, path, strings.Repeat("x", 10<<20+1), 0o600)
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cmd := l.command(args...)
			cmd.Stderr = f
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() }()
			eventually(t, "the rotation", func() bool {
				info, err := os.Stat(path + ".1")
				now, errNow := os.Stat(path)
				return err == nil && errNow == nil && info.Size() == 10<<20+1 && now.Size() > 0 && now.Size() < 1<<20
			})
		})
	}
}

// A log that the user sends elsewhere is theirs, and so is what lies beside it.
func TestLogOutsideTheHomeIsLeftAlone(t *testing.T) {
	l := newLocal(t)
	path := filepath.Join(t.TempDir(), "mine.log")
	write(t, path, strings.Repeat("x", 10<<20+1), 0o600)
	write(t, path+".1", "older", 0o600)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l.app.Stderr = f
	l.app.keepLogSmall(t.Context())
	if info, err := os.Stat(path); err != nil || info.Size() != 10<<20+1 || read(t, path+".1") != "older" {
		t.Errorf("rotated: %v %v", info, err)
	}
}
