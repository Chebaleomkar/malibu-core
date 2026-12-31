// Package sqlitetest helps tests that open many migrated SQLite databases.
package sqlitetest

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// MigratedPath runs migrate on a fresh database once per process and returns a
// function that gives each caller the path of its own copy. Opening the copy
// runs the migrations again as no-ops, as a restart does. migrate must close
// the database, which checkpoints its WAL into the file.
func MigratedPath(migrate func(path string) error) func(testing.TB) string {
	migrated := sync.OnceValues(func() ([]byte, error) {
		dir, err := os.MkdirTemp("", "migrated-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "test.db")
		if err := migrate(path); err != nil {
			return nil, err
		}
		if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
			return nil, fmt.Errorf("migrated database still has a WAL of %d bytes", info.Size())
		}
		return os.ReadFile(path)
	})
	return func(t testing.TB) string {
		t.Helper()
		data, err := migrated()
		if err != nil {
			t.Fatalf("migrate the shared test database: %v", err)
		}
		path := filepath.Join(t.TempDir(), "test.db")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
}
