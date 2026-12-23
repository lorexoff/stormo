package store

import (
	"database/sql"
	"errors"
	"net/url"
)

// idsAhead is more jobs than anybody submits between two backups.
const idsAhead = 1_000_000

// Backup writes a copy of the database to dst, which gets mode 0600. It may be
// written meanwhile: the copy is that of one moment.
//
// The numbers of the jobs go on far ahead in the copy, and only there: those given
// after it would be given twice once it is restored, and a client that still waits
// for one would take the result of another job for its own.
func (s *Store) Backup(dst string) (err error) {
	if err := backup(s.db, dst); err != nil {
		return err
	}
	// Without a WAL, so that all of the copy is in the one file.
	db, err := sql.Open("sqlite", "file:"+url.PathEscape(dst)+"?_txlock=immediate&_pragma=journal_mode(DELETE)"+synced)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`BEGIN;
		INSERT INTO sqlite_sequence (name, seq) SELECT 'jobs', 0 WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'jobs');
		UPDATE sqlite_sequence SET seq = seq + ? WHERE name = 'jobs';
		COMMIT`, idsAhead)
	return err
}
