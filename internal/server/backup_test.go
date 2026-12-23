package server

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
)

func command(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
}

// A backup taken while the coordinator runs is restored with the steps of
// docs/operations.md, and a job is read from it.
func TestBackupAndRestore(t *testing.T) {
	for _, withFiles := range []bool{true, false} {
		t.Run("files="+strconv.FormatBool(withFiles), func(t *testing.T) {
			e := newEnv(t, "n1")
			for name, content := range map[string]string{"api-token": "secret-api-token\n", "key.pem": "the key", "cert.pem": "the certificate"} {
				e.must(os.WriteFile(filepath.Join(e.dir, name), []byte(content), 0o600))
			}
			id := e.submit(e.request("done"))
			lease := e.start("n1")
			e.must(e.c.writeLog(t.Context(), e.c.caller("n1"), lease, 0, []byte("the output\n")))
			e.must(e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, "dist/a.bin", strings.NewReader("artifact")))
			e.must(e.c.Complete(t.Context(), "n1", lease, model.Outcome{Success: true}))
			outside := filepath.Join(t.TempDir(), "outside")
			e.must(os.WriteFile(outside, []byte("not of the coordinator"), 0o600))
			e.must(os.Symlink(outside, filepath.Join(e.c.leaseDir(lease), "artifacts", "link")))

			// One waits, and there is nobody to run it before the restore.
			waiting := e.submit(e.request("waiting"))

			// Writes go on meanwhile.
			stop, done := make(chan struct{}), make(chan struct{})
			more := e.request("test")
			more.Fresh = true
			go func() {
				defer close(done)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					if _, err := e.c.Submit(t.Context(), "local", more); err != nil {
						t.Error(err)
						return
					}
				}
			}()
			file := filepath.Join(t.TempDir(), "backup")
			err := Backup(t.Context(), e.dir, file, withFiles, e.clk.now)
			close(stop)
			<-done
			e.must(err)
			info, err := os.Stat(file)
			e.must(err)
			later := e.request("later")
			known, err := strconv.Atoi(e.submit(later)) // a client goes on waiting for this one
			e.must(err)
			if known >= 1_000_000 {
				t.Errorf("the backup changed the numbers of the running coordinator: %d", known)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("mode %v", info.Mode())
			}
			if left, err := os.ReadDir(filepath.Dir(file)); err != nil || len(left) != 1 {
				t.Errorf("next to the backup: %v, %v", left, err)
			}

			// The steps of the guide: stop the server, make the folder anew, put the
			// copy in it, start the server.
			e.must(e.c.Close())
			e.must(os.RemoveAll(e.dir))
			e.must(os.Mkdir(e.dir, 0o700))
			if withFiles {
				command(t, "tar", "-xpf", file, "-C", e.dir)
			} else {
				command(t, "cp", file, filepath.Join(e.dir, "stormo.db"))
				command(t, "chmod", "600", filepath.Join(e.dir, "stormo.db"))
			}
			e.open()

			v := e.job(id)
			if v.Job.State != model.JobSucceeded || len(v.Attempts) != 1 {
				t.Fatalf("restored job: %+v", v)
			}
			// The one that waited runs again, if its code came with the copy.
			next := e.start("n1")
			if a, err := e.c.store.Attempt(t.Context(), next); err != nil || a.JobID != waiting {
				t.Fatalf("started %+v, %v; want job %s", a, err, waiting)
			}
			_, err = e.c.snapshotOf(t.Context(), "n1", e.job(waiting).Job.SnapshotID)
			if withFiles {
				e.must(err)
				e.must(e.c.Complete(t.Context(), "n1", next, model.Outcome{Success: true}))
			} else if !errors.Is(err, archive.ErrNotFound) {
				t.Errorf("code of the job that waited: %v", err)
			}
			// A number that was given after the copy is not given again.
			if _, err := e.c.Job(t.Context(), strconv.Itoa(known)); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("job %d is known: %v", known, err)
			}
			again := e.request("new")
			if id, err := strconv.Atoi(e.submit(again)); err != nil || id <= known {
				t.Errorf("job %d after job %d, %v", id, known, err)
			}
			var check string
			db, err := sql.Open("sqlite", filepath.Join(e.dir, "stormo.db"))
			e.must(err)
			defer db.Close()
			e.must(db.QueryRow(`PRAGMA integrity_check`).Scan(&check))
			if check != "ok" {
				t.Errorf("integrity: %s", check)
			}
			if a, err := e.c.store.AccessByToken(t.Context(), hash([]byte(apiToken))); err != nil || a.State != model.AccessValid {
				t.Errorf("access local: %+v, %v", a, err)
			}
			var files []string
			e.must(filepath.WalkDir(e.dir, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					rel, _ := filepath.Rel(e.dir, p)
					files = append(files, filepath.ToSlash(rel))
				}
				return err
			}))
			if !withFiles {
				for _, name := range []string{"api-token", "key.pem", "cert.pem"} {
					if slices.Contains(files, name) {
						t.Errorf("%s is in a backup of the database", name)
					}
				}
				return
			}
			for name, want := range map[string]string{"api-token": "secret-api-token\n", "key.pem": "the key", "cert.pem": "the certificate",
				"leases/" + lease + "/log": "the output\n", "leases/" + lease + "/artifacts/dist/a.bin": "artifact"} {
				got, err := os.ReadFile(filepath.Join(e.dir, name))
				if string(got) != want {
					t.Errorf("%s: %q, %v", name, got, err)
				}
				if info, err := os.Stat(filepath.Join(e.dir, name)); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("%s: %v, %v", name, info, err)
				}
			}
			if slices.ContainsFunc(files, func(f string) bool { return strings.HasSuffix(f, "/link") || strings.Contains(f, "/tmp/") }) {
				t.Errorf("a link or an upload was archived: %v", files)
			}
			// The code of a job is whole.
			for _, id := range []string{v.Job.SnapshotID} {
				if missing, err := e.c.archive.Touch(id); err != nil || len(missing) > 0 {
					t.Errorf("snapshot: missing %v, %v", missing, err)
				}
			}
		})
	}
}

// A content or a log that is pruned while the archive is written is left out.
func TestBackupSkipsWhatDisappears(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if err := addFile(w, root, "gone", "gone"); err != nil {
		t.Errorf("got %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tar.NewReader(&out).Next(); err != io.EOF {
		t.Errorf("an entry: %v", err)
	}
}

func TestBackupRefuses(t *testing.T) {
	e := newEnv(t)
	for _, file := range []string{filepath.Join(e.dir, "stormo.db"), filepath.Join(e.dir, "leases", "x")} {
		if err := Backup(t.Context(), e.dir, file, false, store.Clock(e.clk.now)); err == nil {
			t.Errorf("%s: accepted", file)
		}
	}
	if err := Backup(t.Context(), t.TempDir(), filepath.Join(t.TempDir(), "b"), false, e.clk.now); err == nil {
		t.Error("a folder without a database: accepted")
	}
}
