package cli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Ctrl-C, then a second one while compose down
// works: the terminal signals the whole process group, and down must finish.
func TestSecondInterruptDoesNotStopTheCleanup(t *testing.T) {
	l := newLocal(t)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  held:
    run: touch "$UP" && sleep 30
    env: { UP: "`+l.release+`.run" }
    needs: { services: [postgres], location: local }
`, 0o600)
	write(t, filepath.Join(l.app.Cwd, "stormo.services.yml"), "services: {postgres: {image: x}}\n", 0o600)
	bin := t.TempDir()
	down, done := l.release+".down", l.release+".done"
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
*" config "*) echo '{}' ;;
*" ps "*) echo '{"Service":"postgres","State":"running"}' ;;
*" down "*) [ -e '`+l.release+`.run' ] || exit 0; touch '`+down+`'; sleep 2; touch '`+done+`' ;;
esac
`, 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cmd := l.command("run", "held", "--allow-local-services")
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // a terminal of its own
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	exists := func(path string) func() bool {
		return func() bool { _, err := os.Stat(path); return err == nil }
	}
	eventually(t, "running", exists(l.release+".run"))
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	eventually(t, "cleaning up", exists(down))
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if !exists(done)() {
		t.Fatalf("down did not finish:\n%s", out)
	}
	contains(t, out.String(), "cancelled")
}
