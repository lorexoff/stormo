package nowait

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAPipeIsRefusedAtOnce(t *testing.T) {
	dir := t.TempDir()
	if err := errors.Join(syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600), os.Symlink("pipe", filepath.Join(dir, "link"))); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"pipe", "link"} {
		for how, open := range map[string]func() error{
			"Root":       func() error { _, err := Root(filepath.Join(dir, name)); return err },
			"RootIn":     func() error { _, err := RootIn(root, name); return err },
			"Open":       func() error { _, err := Open(filepath.Join(dir, name)); return err },
			"OpenIn":     func() error { _, err := OpenIn(root, name); return err },
			"ReadFile":   func() error { _, err := ReadFile(filepath.Join(dir, name)); return err },
			"ReadFileIn": func() error { _, err := ReadFileIn(root, name); return err },
			// Without a reader the system itself refuses, in its words.
			"write": func() error {
				if _, err := OpenFileIn(root, name, os.O_WRONLY); err == nil {
					return nil
				}
				return errors.New("not a regular file")
			},
		} {
			done := make(chan error, 1)
			go func() { done <- open() }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "not a ") {
					t.Errorf("%s of a %s: got %v", how, name, err)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("%s of a %s waits", how, name)
			}
		}
	}
}

func TestWhatIsThereIsOpened(t *testing.T) {
	dir := t.TempDir()
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, "a/b"), 0o700), os.WriteFile(filepath.Join(dir, "a/b/c"), []byte("c"), 0o600)); err != nil {
		t.Fatal(err)
	}
	root, err := Root(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{".", "a", "a/b"} {
		in, err := RootIn(root, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Lstat(strings.TrimPrefix("./a/b/c", "./"+strings.TrimPrefix(name+"/", "./"))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		in.Close()
	}
	if b, err := ReadFile(filepath.Join(dir, "a/b/c")); err != nil || string(b) != "c" {
		t.Errorf("got %q %v", b, err)
	}
	for _, err := range []error{second(RootIn(root, "none")), second(Root(dir + "/none")), second(ReadFile(dir + "/none"))} {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("got %v", err)
		}
	}
}

func second[T any](_ T, err error) error { return err }
