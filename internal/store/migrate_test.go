package store

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReopenChangesNothing(t *testing.T) {
	e := newEnvOn(t, Open)
	id := e.enqueue(NewJob{})
	for range 3 {
		e.reopen()
	}
	e.wantJob(id, "queued")
	if m, _ := filepath.Glob(e.path + ".*"); len(m) != 0 {
		t.Errorf("unexpected backups %v", m)
	}
}

func TestNewerDatabaseIsRefused(t *testing.T) {
	e := newEnvOn(t, Open)
	if _, err := e.s.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	e.s.Close()
	_, err := Open(e.path, e.clk.now)
	if err == nil || !strings.Contains(err.Error(), "database was created by a newer stormo") {
		t.Fatalf("err = %v", err)
	}
}

func TestMigrationKeepsBackup(t *testing.T) {
	e := newEnvOn(t, Open)
	id := e.enqueue(NewJob{})
	e.s.Close()

	broken := append(slices.Clone(migrations), `CREATE TABLE extra (x INTEGER); SELECT nonsense;`)
	if _, err := open(e.path, e.clk.now, broken, synced); err == nil {
		t.Fatal("broken migration accepted")
	}
	// The failed attempt left a backup behind; it must not block the next one.
	s, err := open(e.path, e.clk.now, append(slices.Clone(migrations), `CREATE TABLE extra (x INTEGER)`), synced)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.wantJob(id, "queued")
	if _, err := s.db.Exec(`INSERT INTO extra VALUES (1)`); err != nil {
		t.Error(err)
	}

	bak := fmt.Sprintf("%s.v%d.bak", e.path, len(migrations))
	if fi, err := os.Stat(bak); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup: %v, %v", fi, err)
	}
	old, err := Open(bak, e.clk.now)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if j, err := old.Job(t.Context(), id); err != nil || j.ID != id {
		t.Errorf("job in backup: %v, %v", j, err)
	}
}

func TestOddPathAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "100% done?.txt#1 è")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "a?b#c%20.db"), newClock().now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNode(t.Context(), "n1", "h1", false); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 { // database, WAL, shared memory
		t.Errorf("files: %v", entries)
	}
	for _, f := range entries {
		if fi, _ := f.Info(); fi.Mode().Perm() != 0o600 || !strings.HasPrefix(f.Name(), "a?b#c%20.db") {
			t.Errorf("%s has mode %v", f.Name(), fi.Mode())
		}
	}
}

func TestPragmas(t *testing.T) {
	e := newEnvOn(t, Open)
	for name, want := range map[string]string{
		"journal_mode": "wal", "synchronous": "2", "fullfsync": "1", "busy_timeout": "5000", "foreign_keys": "1",
	} {
		var got string
		if err := e.s.db.QueryRow(`PRAGMA ` + name).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestPutBack(t *testing.T) {
	e := newEnvOn(t, Open)
	id := e.enqueue(NewJob{})
	e.s.Close()
	known := Known()
	migrated := func() {
		t.Helper()
		s, err := open(e.path, e.clk.now, append(slices.Clone(migrations), `DROP TABLE nodes`), synced)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if v, err := Schema(e.path); err != nil || v != known+1 {
			t.Fatalf("version %d, %v", v, err)
		}
	}
	for _, name := range []string{".failed", ".failed.2"} { // never over that of another time
		migrated()
		// What a server that was killed leaves: with the other database it would be
		// written into that.
		for _, side := range []string{"-wal", "-shm"} {
			if err := os.WriteFile(e.path+side, []byte("of the new one"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		aside, err := PutBack(e.path, known)
		if err != nil || aside != e.path+name {
			t.Fatalf("%q, %v", aside, err)
		}
		for _, side := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(e.path + side); err == nil {
				t.Errorf("%s stays", side)
			}
			if b, _ := os.ReadFile(aside + side); string(b) != "of the new one" {
				t.Errorf("%s was not kept: %q", side, b)
			}
		}
		if fi, err := os.Stat(e.path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%v, %v", fi, err)
		}
		e.s, err = Open(e.path, e.clk.now)
		if err != nil {
			t.Fatal(err)
		}
		e.wantJob(id, "queued")
		e.s.Close()
	}
	// Without a good copy nothing is touched.
	migrated()
	if err := os.Rename(backupOf(e.path, known), backupOf(e.path, known-1)); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{known, known - 1} {
		if _, err := PutBack(e.path, version); err == nil {
			t.Errorf("version %d was put back", version)
		}
	}
	if v, err := Schema(e.path); err != nil || v != known+1 {
		t.Errorf("version %d, %v", v, err)
	}
	if _, err := os.Stat(e.path + ".failed.3"); err == nil {
		t.Error("set aside for nothing")
	}
	if _, err := Schema(e.path + ".none"); err == nil {
		t.Error("a database that is not there has a version")
	}
}
