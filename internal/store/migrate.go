package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// migrations take the database from version i to i+1. Released entries never
// change. Times are Unix nanoseconds, 0 when unset.
var migrations = []string{`
CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value INTEGER NOT NULL
) STRICT;

CREATE TABLE jobs (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	project         TEXT NOT NULL,
	name            TEXT NOT NULL,
	snapshot_id     TEXT NOT NULL,
	key             TEXT NOT NULL,
	idempotency_key TEXT NOT NULL,
	submitter       TEXT NOT NULL,
	source          TEXT NOT NULL,
	setup           TEXT NOT NULL,
	forced_node     TEXT NOT NULL,
	fresh           INTEGER NOT NULL,
	spec            TEXT NOT NULL,
	state           TEXT NOT NULL DEFAULT 'queued' CHECK (state IN
		('queued', 'running', 'succeeded', 'failed', 'infra_failed', 'cancelled', 'no_node')),
	wait            TEXT NOT NULL DEFAULT '',
	wait_reason     TEXT NOT NULL DEFAULT '',
	wait_since      INTEGER NOT NULL,
	outcome         TEXT NOT NULL DEFAULT '{}',
	created         INTEGER NOT NULL,
	finished        INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX jobs_state ON jobs (state);
CREATE INDEX jobs_idempotency ON jobs (submitter, idempotency_key) WHERE idempotency_key != '';

CREATE TABLE attempts (
	id         INTEGER PRIMARY KEY,
	lease      TEXT NOT NULL UNIQUE,
	job_id     INTEGER NOT NULL REFERENCES jobs (id),
	node_id    TEXT NOT NULL, -- kept after the node is removed
	number     INTEGER NOT NULL DEFAULT 0,
	state      TEXT NOT NULL CHECK (state IN ('assigned', 'started', 'suspect', 'superseded', 'done')),
	cause      TEXT NOT NULL DEFAULT '',
	outcome    TEXT NOT NULL DEFAULT '{}',
	assigned   INTEGER NOT NULL,
	started    INTEGER NOT NULL DEFAULT 0,
	suspect_at INTEGER NOT NULL DEFAULT 0,
	expires    INTEGER NOT NULL,
	deadline   INTEGER NOT NULL DEFAULT 0,
	ended      INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX attempts_job ON attempts (job_id);
CREATE INDEX attempts_state ON attempts (state, node_id);
CREATE UNIQUE INDEX one_assigned ON attempts (job_id) WHERE state = 'assigned';
CREATE UNIQUE INDEX one_holder ON attempts (job_id) WHERE state IN ('started', 'suspect');
CREATE UNIQUE INDEX attempt_number ON attempts (job_id, number) WHERE number > 0;

CREATE TABLE failures (
	job_id  INTEGER NOT NULL REFERENCES jobs (id),
	node_id TEXT NOT NULL,
	at      INTEGER NOT NULL,
	PRIMARY KEY (job_id, node_id)
) STRICT;

CREATE TABLE nodes (
	id         TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	info       TEXT NOT NULL DEFAULT '{}',
	projects   TEXT NOT NULL DEFAULT '[]',
	last_seen  INTEGER NOT NULL DEFAULT 0,
	drained    INTEGER NOT NULL DEFAULT 0
) STRICT;
`, `
-- One-time codes with which nodes register themselves.
CREATE TABLE join_codes (
	hash       TEXT PRIMARY KEY,
	node_id    TEXT NOT NULL,
	replaces   INTEGER NOT NULL, -- whether the node may exist already
	expires    INTEGER NOT NULL,
	token_hash TEXT NOT NULL DEFAULT '' -- what it was used for
) STRICT;
`, `
-- What a run is compared with. Of the jobs before this nothing is known.
ALTER TABLE jobs ADD COLUMN commit_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN dirty INTEGER NOT NULL DEFAULT 1; -- the tree was not that of the commit
ALTER TABLE jobs ADD COLUMN only TEXT NOT NULL DEFAULT ''; -- the tests to repeat, in JSON; empty: all of them
CREATE INDEX jobs_runs ON jobs (project, name, commit_id);
`, `
CREATE TABLE accesses (
	name       TEXT PRIMARY KEY, -- never given twice
	token_hash TEXT NOT NULL UNIQUE,
	role       TEXT NOT NULL CHECK (role IN ('viewer', 'user', 'admin')),
	created    INTEGER NOT NULL,
	expires    INTEGER NOT NULL DEFAULT 0,
	last_used  INTEGER NOT NULL DEFAULT 0,
	revoked    INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE audit (
	id      INTEGER PRIMARY KEY,
	at      INTEGER NOT NULL,
	who     TEXT NOT NULL,
	action  TEXT NOT NULL,
	object  TEXT NOT NULL,
	outcome TEXT NOT NULL,
	detail  TEXT NOT NULL,
	count   INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX audit_at ON audit (at);

-- There was one token, now that of the access "local".
UPDATE jobs SET submitter = 'local';
`}

var errNewer = errors.New("database was created by a newer stormo")

func migrate(db *sql.DB, path string, migrations []string) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return errNewer
	}
	if version > 0 && version < len(migrations) {
		if err := backup(db, fmt.Sprintf("%s.v%d.bak", path, version)); err != nil {
			return fmt.Errorf("back up before migrating: %w", err)
		}
	}
	for ; version < len(migrations); version++ {
		if err := migrateOne(db, migrations[version], version+1); err != nil {
			return fmt.Errorf("migrate to version %d: %w", version+1, err)
		}
	}
	return nil
}

func migrateOne(db *sql.DB, statements string, version int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(statements); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return err
	}
	return tx.Commit()
}

// backup copies the database to dst. It goes through a temporary name, so an
// interrupted copy is never taken for a good one and never blocks the next.
func backup(db *sql.DB, dst string) error {
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600) //nolint:gosec // G304: next to the database
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
