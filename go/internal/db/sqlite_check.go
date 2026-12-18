package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"modernc.org/sqlite"
)

var registerOnce sync.Once

// RegisterSQLiteFunctions registers StockAI's deterministic custom scalar functions
// on modernc.org/sqlite so capability-protected triggers accept writes from Go.
func RegisterSQLiteFunctions() {
	registerOnce.Do(func() {
		sqlite.MustRegisterDeterministicScalarFunction(
			"stockai_write_capability",
			0,
			func(ctx *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				return int64(3), nil
			},
		)
	})
}

// WalFixed matches backend/cloud/store.py wal_fixed():
// requires SQLite >= 3.51.3, or backported 3.50.7+, or 3.44.6+.
func WalFixed(version string) bool {
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) < 3 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	if major > 3 {
		return true
	}
	if major < 3 {
		return false
	}
	if minor > 51 || (minor == 51 && patch >= 3) {
		return true
	}
	if minor == 50 && patch >= 7 {
		return true
	}
	if minor == 44 && patch >= 6 {
		return true
	}
	return false
}

// OpenSQLite opens a modernc.org/sqlite database with StockAI pragmas and custom functions registered.
func OpenSQLite(dsn string) (*sql.DB, error) {
	RegisterSQLiteFunctions()
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	for _, pragma := range []string{
		"PRAGMA foreign_keys=ON",
		"PRAGMA secure_delete=ON",
		"PRAGMA busy_timeout=15000",
	} {
		if _, err := conn.Exec(pragma); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	return conn, nil
}

// SQLiteVersion queries SELECT sqlite_version() from the embedded driver.
func SQLiteVersion(conn *sql.DB) (string, error) {
	var ver string
	if err := conn.QueryRow("SELECT sqlite_version()").Scan(&ver); err != nil {
		return "", err
	}
	return ver, nil
}
