package update

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

const oldProgram = "#!/bin/sh\necho the one of before\n"

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// install puts a program in a folder, with a link to it in another, and returns
// both paths.
func install(t *testing.T) (link, file string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link, file = filepath.Join(dir, "bin", "stormo"), filepath.Join(dir, "opt", "stormo")
	for _, d := range []string{"bin", "opt"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte(oldProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o755); err != nil { // whatever the umask
		t.Fatal(err)
	}
	if err := os.Symlink("../opt/stormo", link); err != nil {
		t.Fatal(err)
	}
	return link, file
}

func installed(t *testing.T) (p *Program, file string) {
	t.Helper()
	link, file := install(t)
	p, err := Open(link)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, file
}

func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, e := range entries {
		all = append(all, e.Name())
	}
	return strings.Join(all, " ")
}

func TestReplaceAndPutBack(t *testing.T) {
	s := newSite(t)
	fresh := saying("v0.3.1", here)
	s.publish(t, "v0.3.1", fresh)
	r, err := Find(t.Context(), "v0.3.1", "")
	if err != nil {
		t.Fatal(err)
	}
	link, file := install(t)
	p, err := Open(link)
	if err != nil {
		t.Fatal(err)
	}
	if p.Path != file || p.Previous != file+".previous" {
		t.Errorf("the program is %s, the one of before %s", p.Path, p.Previous)
	}
	if err := p.Fetch(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if got := read(t, file); got != oldProgram {
		t.Fatalf("Fetch changed the program to %q", got)
	}
	if err := p.Replace(); err != nil {
		t.Fatal(err)
	}
	if read(t, file) != fresh || read(t, p.Previous) != oldProgram {
		t.Error("the new program is not in its place, or the one of before was not kept")
	}
	for _, f := range []string{file, p.Previous} {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("%s: %v, %v: others could run the program", f, info.Mode(), err)
		}
	}
	if to, err := os.Readlink(link); err != nil || to != "../opt/stormo" {
		t.Errorf("the link leads to %q, %v", to, err)
	}
	if err := p.Replace(); err == nil {
		t.Error("replaced twice with one program")
	}
	if err := p.PutBack(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, file); got != oldProgram {
		t.Errorf("put back: %q", got)
	}
	if err := p.PutBack(); err == nil || read(t, file) != oldProgram {
		t.Errorf("put back twice: %v", err)
	}
	p.Close()
	if got := names(t, filepath.Dir(file)); got != "stormo" {
		t.Errorf("left in the folder: %s", got)
	}
}

func TestFetchRefuses(t *testing.T) {
	for name, c := range map[string]struct{ program, served, want string }{
		"another file":       {saying("v0.3.1", here), saying("v0.3.1", here) + "\n", "is not the file that was signed"},
		"a file cut":         {saying("v0.3.1", here), "#!/bin/sh\n", "is not the file that was signed"},
		"another platform":   {saying("v0.3.1", "plan9/mips"), "", `says that it is "v0.3.1" for "plan9/mips"`},
		"another version":    {saying("v0.3.0", here), "", `says that it is "v0.3.0"`},
		"no version":         {"#!/bin/sh\necho hello\n", "", "does not say its version"},
		"it fails":           {"#!/bin/sh\necho too old >&2\nexit 1\n", "", "does not run on this computer: nothing was changed: exit status 1: too old"},
		"for other machines": {"\x7fELF\x01\x01\x01 not really", "", "does not run on this computer"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			s.publish(t, "v0.3.1", c.program)
			if c.served != "" {
				s.files["/download/v0.3.1/"+programName("v0.3.1")] = c.served
			}
			p, file := installed(t)
			r, err := Find(t.Context(), "v0.3.1", "")
			if err != nil {
				t.Fatal(err)
			}
			wantError(t, p.Fetch(t.Context(), r), model.ExitConfig, c.want)
			if err := p.Replace(); err == nil {
				t.Error("replaced with what was refused")
			}
			if got := names(t, filepath.Dir(file)); got != "stormo" || read(t, file) != oldProgram {
				t.Errorf("left in the folder: %s", got)
			}
		})
	}
}

func TestFetchStopped(t *testing.T) {
	s := newSite(t)
	s.publish(t, "v0.3.1", "#!/bin/sh\nexec sleep 60\n")
	p, _ := installed(t)
	r, err := Find(t.Context(), "v0.3.1", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	was := reached
	defer func() { reached = was }()
	reached = func(string) { cancel() }
	if err := p.Fetch(ctx, r); !errors.Is(err, context.Canceled) || ExitCode(err) != model.ExitInfra {
		t.Errorf("stopped: %v", err)
	}
}

// "stormo doctor" takes the lock for an instant, to look whether an update runs.
func TestLockWaitsForWhoOnlyLooks(t *testing.T) {
	link, file := install(t)
	folder, err := os.Open(filepath.Dir(file))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(folder.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { _ = folder.Close() })
	p, err := Open(link)
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
}

func TestOpenRefuses(t *testing.T) {
	link, file := install(t)
	first, err := Open(link)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Open(file)
	wantError(t, err, model.ExitConfig, "another update of "+file+" is running")
	first.Close()

	if os.Geteuid() == 0 {
		t.Log("root can write in every folder: the rest was not tried")
		return
	}
	dir := filepath.Dir(file)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	_, err = Open(link)
	wantError(t, err, model.ExitConfig, "you cannot write in "+dir)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("not told that another user could: %v", err)
	}
	// Who only restarts the services of the program needs no more than the lock.
	p, err := Lock(link)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	_, err = Lock(link)
	wantError(t, err, model.ExitConfig, "another update of "+file+" is running")
}

// killedAt is where the process of TestKilledAnywhere kills itself.
const killedAt = "STORMO_TEST_KILLED_AT"

func TestKilledAnywhere(t *testing.T) {
	fresh := saying("v0.3.1", here)
	if step := os.Getenv(killedAt); step != "" { // the process that dies
		reached = func(s string) {
			if s == step {
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}
		}
		restore := SetForTest("", nil, os.Getenv("SIGNERS"))
		defer restore()
		r, err := Find(t.Context(), "", os.Getenv("FROM"))
		if err != nil {
			t.Fatal(err)
		}
		p, err := Open(os.Getenv("PROGRAM"))
		if err != nil {
			t.Fatal(err)
		}
		t.Fatal(errors.Join(p.Fetch(t.Context(), r), p.Replace(), p.PutBack()), "not killed")
	}

	key, from := newTouchKey(t), t.TempDir()
	sums := sumOf(fresh, programName("v0.3.1"))
	for name, content := range map[string]string{sumsFile: sums, signatureFile: key.sign(t, namespace, sums, 1), programName("v0.3.1"): fresh} {
		if err := os.WriteFile(filepath.Join(from, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for step, want := range map[string]struct{ program, previous string }{
		"fetched":  {oldProgram, ""},
		"tried":    {oldProgram, ""},
		"copied":   {oldProgram, ""},
		"kept":     {oldProgram, oldProgram},
		"replaced": {fresh, oldProgram},
		"put back": {oldProgram, ""},
	} {
		t.Run(step, func(t *testing.T) {
			link, file := install(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestKilledAnywhere$")
			cmd.Env = append(os.Environ(), killedAt+"="+step, "SIGNERS="+key.line("release"), "FROM="+from, "PROGRAM="+link)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("not killed: %v: %s", err, out)
			}
			if got := read(t, link); got != want.program {
				t.Errorf("the program is %q", got)
			}
			if got, _ := os.ReadFile(file + ".previous"); string(got) != want.previous {
				t.Errorf("the one of before is %q", got)
			}
			// The lock went with the process, and what it left goes away.
			p, err := Open(link)
			if err != nil {
				t.Fatal(err)
			}
			p.Close()
			if got := strings.TrimSuffix(names(t, filepath.Dir(file)), " stormo.previous"); got != "stormo" {
				t.Errorf("left in the folder: %s", got)
			}
		})
	}
}
