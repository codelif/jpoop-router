package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// backupRetention is how many database backups to keep.
const backupRetention = 14

// Backup writes a consistent copy of the database.
//
// SQLite's VACUUM INTO produces a complete, defragmented copy while other
// connections keep working — unlike copying the file, which under WAL would
// capture a database missing its most recent commits.
//
// Note that captive passwords in the copy remain encrypted: the key lives in
// /etc and is deliberately not part of the backup, so a backup that leaks is
// not a credential disclosure.
func (d *Daemon) Backup(ctx context.Context) (string, error) {
	directory := filepath.Join(d.cfg.Paths.BackupDir, "database")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", fmt.Errorf("backup: %w", err)
	}

	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	name := fmt.Sprintf("router-%s-%s.db",
		time.Now().Format("20060102-150405"), hex.EncodeToString(suffix))
	path := filepath.Join(directory, name)

	// VACUUM INTO refuses to overwrite, so a name collision fails loudly
	// rather than silently replacing an existing backup.
	if _, err := d.store.DB().ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return "", fmt.Errorf("backup: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}

	if err := pruneBackups(directory, backupRetention); err != nil {
		d.log.Warn("could not prune old backups", "error", err)
	}
	return path, nil
}

// BackupInfo describes one stored backup.
type BackupInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	At   int64  `json:"at"`
}

// ListBackups reports what backups exist, newest first.
//
// Names, sizes and times only — never contents. Reading a backup out through
// the console would move the whole database, captive passwords included,
// through the unprivileged process that deliberately holds no database handle.
func (d *Daemon) ListBackups() ([]BackupInfo, error) {
	directory := filepath.Join(d.cfg.Paths.BackupDir, "database")
	entries, err := filepath.Glob(filepath.Join(directory, "router-*.db"))
	if err != nil {
		return nil, err
	}

	// Names embed a sortable timestamp, so lexical order is chronological.
	sort.Sort(sort.Reverse(sort.StringSlice(entries)))

	backups := make([]BackupInfo, 0, len(entries))
	for _, path := range entries {
		info, err := os.Stat(path)
		if err != nil {
			// A backup pruned between the glob and the stat is not an error
			// worth failing the whole listing over.
			continue
		}
		backups = append(backups, BackupInfo{
			Name: filepath.Base(path),
			Size: info.Size(),
			At:   info.ModTime().Unix(),
		})
	}
	return backups, nil
}

// pruneBackups keeps the newest retain files and deletes the rest.
func pruneBackups(directory string, retain int) error {
	entries, err := filepath.Glob(filepath.Join(directory, "router-*.db"))
	if err != nil {
		return err
	}
	if len(entries) <= retain {
		return nil
	}
	// Names embed a sortable timestamp, so lexical order is chronological.
	sort.Sort(sort.Reverse(sort.StringSlice(entries)))
	for _, path := range entries[retain:] {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// VerifyBackup runs an integrity check against a backup file.
func (d *Daemon) VerifyBackup(ctx context.Context, path string) error {
	var result string
	err := d.store.DB().QueryRowContext(ctx,
		`SELECT integrity_check FROM pragma_integrity_check(?)`, path).Scan(&result)
	if err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("backup: integrity check reported %q", result)
	}
	return nil
}
