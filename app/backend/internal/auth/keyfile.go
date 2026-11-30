package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// master.key and the data it opens must stay together. The database records
// the SHA-256 fingerprint of the key (table master_key); a restore writes
// the restored key's fingerprint in its transaction and keeps the key it
// replaces as master.key.previous until the outcome is known. At startup a
// key that does not match the fingerprint is refused, and master.key.previous
// is put back only when it matches.

const (
	keyFile         = "master.key"
	previousKeyFile = "master.key.previous"
)

// errKeyUnsettled reports a restore whose COMMIT outcome could not be read
// back: the service then refuses sealed operations and readiness until a
// restart settles the key from the fingerprint.
var errKeyUnsettled = errors.New("the restore's outcome is unknown: restart the backend, which settles master.key from the recorded fingerprint")

// keyFault, when set by tests, injects failures at named stages of a key
// switch (see export.go).
var keyFault func(stage string) error

func fault(stage string) error {
	if keyFault == nil {
		return nil
	}
	return keyFault(stage)
}

func fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

// checkKey compares key with the fingerprint the database records, after
// recording it for a database that has none (a new one, or one from before
// schema version 2). On a mismatch it puts master.key.previous back when
// that file matches, and otherwise refuses: the key is never replaced
// automatically by one that does not open the data.
func checkKey(ctx context.Context, db *sql.DB, directory string, key []byte) ([]byte, error) {
	if _, err := db.ExecContext(ctx, "INSERT INTO master_key(sha256) VALUES($1) ON CONFLICT(id) DO NOTHING", fingerprint(key)); err != nil {
		return nil, err
	}
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT sha256 FROM master_key").Scan(&stored); err != nil {
		return nil, err
	}
	if stored == fingerprint(key) {
		if err := removeKeyFile(directory, previousKeyFile); err != nil {
			return nil, err
		}
		return key, nil
	}
	previous, err := os.ReadFile(filepath.Join(directory, previousKeyFile))
	if err == nil && len(previous) == 32 && fingerprint(previous) == stored {
		if err := writeKeyFile(directory, keyFile, previous); err != nil {
			return nil, err
		}
		if err := removeKeyFile(directory, previousKeyFile); err != nil {
			return nil, err
		}
		return previous, nil
	}
	return nil, errors.New("master.key does not match the key recorded in the database, so the sealed data cannot be opened with it; " +
		"put back the master.key that belongs to this database (an interrupted restore keeps the earlier one as master.key.previous). " +
		"The key is never replaced automatically")
}

// switchKey replaces master.key with key and commits, all while it holds
// the key lock, so no request pairs the restored data with the other key:
//
//  1. The current key is written as master.key.previous, then key as
//     master.key (each a synced temporary file, a rename, and a synced
//     directory). If either fails, the current key is put back and nothing
//     is committed.
//  2. COMMIT. When it reports an error, the outcome is read back on a fresh
//     connection from the recorded fingerprint: committed means the switch
//     stands; not committed means the current key is put back; unknown
//     leaves both files for the next start and marks the key unsettled.
//  3. The key switches in memory and master.key.previous is removed.
func (s *Service) switchKey(key []byte, commit, rollback func() error) error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	current := s.key
	if err := writeKeyFile(s.dir, previousKeyFile, current); err != nil {
		return errors.Join(err, removeKeyFile(s.dir, previousKeyFile))
	}
	if err := writeKeyFile(s.dir, keyFile, key); err != nil {
		return errors.Join(err, s.putBack(current))
	}
	// A COMMIT the server refuses ends the transaction; an injected
	// failure does the same through rollback.
	err := fault("commit")
	if err != nil {
		_ = rollback()
	} else if err = commit(); err == nil {
		err = fault("acknowledgement")
	}
	if err != nil {
		committed, known := s.committedKey(fingerprint(key), fingerprint(current))
		switch {
		case !known:
			s.unsettled = true
			return errKeyUnsettled
		case !committed:
			return errors.Join(err, s.putBack(current))
		}
	}
	s.key = key
	// A leftover master.key.previous is removed at the next start, when the
	// key matches the fingerprint.
	_ = removeKeyFile(s.dir, previousKeyFile)
	return nil
}

// putBack restores the current key as master.key after a switch that did
// not commit. The running service keeps the current key either way; if the
// files cannot be fixed now, the next start does it from the fingerprint.
func (s *Service) putBack(current []byte) error {
	if err := writeKeyFile(s.dir, keyFile, current); err != nil {
		return err
	}
	return removeKeyFile(s.dir, previousKeyFile)
}

// committedKey reads the recorded fingerprint on a fresh connection, a few
// times, and reports whether it is the new key's (committed) or the
// current key's (not committed); anything else is unknown.
func (s *Service) committedKey(next, current string) (committed, known bool) {
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var stored string
		err := s.db.QueryRowContext(ctx, "SELECT sha256 FROM master_key").Scan(&stored)
		cancel()
		if err != nil {
			continue
		}
		switch stored {
		case next:
			return true, true
		case current:
			return false, true
		}
		return false, false
	}
	return false, false
}

// writeKeyFile replaces directory/name atomically: a synced temporary file,
// a rename, and a synced directory.
func writeKeyFile(directory, name string, key []byte) error {
	file, err := os.CreateTemp(directory, ".key-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(key); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(directory, name)); err != nil {
		return err
	}
	if err := fault("renamed " + name); err != nil {
		return err
	}
	return syncDirectory(directory)
}

// removeKeyFile removes directory/name if it exists and syncs the directory.
func removeKeyFile(directory, name string) error {
	err := os.Remove(filepath.Join(directory, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDirectory(directory)
}

func syncDirectory(directory string) error {
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
