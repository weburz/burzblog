package store

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// BackupDir is the folder inside the data directory that holds the copies
// made before a schema upgrade.
const BackupDir = "backups"

// keepBackups is how many of the newest pre-upgrade copies are kept. The newest
// copy from each schema version is kept as well, so a restart loop on a failing
// migration cannot push out the copy taken before an earlier upgrade.
const keepBackups = 5

// backupName matches only the files backupBeforeMigrating writes, so
// retention never touches anything else in the folder. The timestamp sorts
// in time order as text. Group 1 is the schema the copy was taken at, group 2
// the time.
var backupName = regexp.MustCompile(`^burzblog-schema(\d+)-(\d{8}T\d{6}\.\d{3}Z)\.db$`)

// backupBeforeMigrating writes a consistent copy of the database, still at
// schema version, to <data>/backups/burzblog-schema<version>-<UTC time>.db
// with VACUUM INTO, which is safe on a database in WAL mode where a plain
// file copy is not. It refuses to let the migration go on when the copy
// cannot be made.
func (s *Store) backupBeforeMigrating(ctx context.Context, version int) (string, error) {
	dir := filepath.Join(filepath.Dir(s.path), BackupDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", backupError(dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", backupError(dir, err)
	}
	name := fmt.Sprintf("burzblog-schema%d-%s.db", version, s.now().UTC().Format("20060102T150405.000Z"))
	dest := filepath.Join(dir, name)
	if err := s.CopyTo(ctx, dest); err != nil {
		return "", backupError(dest, err)
	}
	slog.Info("database backed up before upgrading its schema",
		"file", dest, "from_schema", version, "to_schema", len(migrations))
	pruneBackups(dir)
	return dest, nil
}

func backupError(path string, err error) error {
	return fmt.Errorf("back up the database before upgrading it: %s: %w\n"+
		"The database was not changed. Free disk space or fix the permissions of the data directory, then start BurzBlog again", path, err)
}

// pruneBackups deletes all but the newest keepBackups pre-upgrade copies and
// the newest copy of each schema version. A copy that cannot be deleted is logged and left alone.
func pruneBackups(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Warn("could not list old database backups", "dir", dir, "error", err)
		return
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && backupName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool {
		return backupName.FindStringSubmatch(names[i])[2] < backupName.FindStringSubmatch(names[j])[2]
	})
	newestOfVersion := map[string]string{}
	for _, n := range names {
		newestOfVersion[backupName.FindStringSubmatch(n)[1]] = n
	}
	for _, n := range names[:max(len(names)-keepBackups, 0)] {
		if newestOfVersion[backupName.FindStringSubmatch(n)[1]] == n {
			continue
		}
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			slog.Warn("could not delete an old database backup", "file", n, "error", err)
		}
	}
}

// CopyTo writes a consistent copy of the database to dest, which must not
// exist, readable only by its owner. It uses VACUUM INTO, which is safe while
// this and other processes keep writing, where a plain file copy of a database
// in WAL mode is not.
func (s *Store) CopyTo(ctx context.Context, dest string) error {
	// Reserve a new private destination. VACUUM INTO accepts an empty file.
	// A failed second copy must never remove the existing backup.
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create database copy: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(dest)
		return err
	}
	quoted := "'" + strings.ReplaceAll(dest, "'", "''") + "'"
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO "+quoted); err != nil {
		os.Remove(dest)
		return err
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		os.Remove(dest)
		return err
	}
	return nil
}
