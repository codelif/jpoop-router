package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/store"
)

// openStore opens the router database directly.
//
// The maintenance commands touch the database rather than going through the
// daemon deliberately: they must work when the daemon will not start, which is
// exactly when an operator needs them. Both processes use SQLite's WAL mode
// and honour its locking, so this is safe alongside a running daemon.
func openStore(cfg *config.Config) (*store.Store, error) {
	key, err := store.LoadOrCreateKey(cfg.Paths.SecretKey)
	if err != nil {
		return nil, err
	}
	return store.Open(store.Options{Path: cfg.Paths.Database, Key: key})
}

// backupDatabase writes a consistent copy and prunes old ones.
func backupDatabase(ctx context.Context, database *store.Store, cfg *config.Config) (string, error) {
	directory := filepath.Join(cfg.Paths.BackupDir, "database")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}

	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	path := filepath.Join(directory, fmt.Sprintf("router-%s-%s.db",
		time.Now().Format("20060102-150405"), hex.EncodeToString(suffix)))

	// VACUUM INTO yields a complete, defragmented copy while the daemon keeps
	// writing. Copying the file under WAL would capture a database missing its
	// most recent commits.
	if _, err := database.DB().ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}

	// Captive passwords in the copy stay encrypted: the key lives in /etc and
	// is deliberately not part of the backup, so a leaked backup is not a
	// credential disclosure.
	entries, err := filepath.Glob(filepath.Join(directory, "router-*.db"))
	if err == nil && len(entries) > 14 {
		sort.Sort(sort.Reverse(sort.StringSlice(entries)))
		for _, old := range entries[14:] {
			os.Remove(old)
		}
	}
	return path, nil
}
