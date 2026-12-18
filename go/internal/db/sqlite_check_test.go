package db

import (
	"path/filepath"
	"testing"
)

func TestSQLiteVersionAndWriteCapabilityTrigger(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "check.sqlite3")
	conn, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	defer conn.Close()

	ver, err := SQLiteVersion(conn)
	if err != nil {
		t.Fatalf("SQLiteVersion failed: %v", err)
	}
	t.Logf("modernc.org/sqlite embedded SQLite version: %s (wal_fixed=%v)", ver, WalFixed(ver))
	if !WalFixed(ver) {
		t.Fatalf("embedded SQLite version %s does NOT satisfy wal_fixed (>= 3.51.3 / 3.50.7 / 3.44.6)", ver)
	}

	var capVal int
	if err := conn.QueryRow("SELECT stockai_write_capability()").Scan(&capVal); err != nil {
		t.Fatalf("SELECT stockai_write_capability() failed: %v", err)
	}
	if capVal != 3 {
		t.Fatalf("unexpected write capability: got %d want 3", capVal)
	}

	// Verify capability-guarded trigger accepts writes.
	_, err = conn.Exec(`
		CREATE TABLE sample(id TEXT PRIMARY KEY);
		CREATE TRIGGER stockai_capability_sample_insert BEFORE INSERT ON sample
		BEGIN
			SELECT CASE WHEN stockai_write_capability() < 3
				THEN RAISE(ABORT, 'StockAI schema requires capability 3')
			END;
		END;
		INSERT INTO sample(id) VALUES('ok');
	`)
	if err != nil {
		t.Fatalf("capability trigger test failed: %v", err)
	}
}
