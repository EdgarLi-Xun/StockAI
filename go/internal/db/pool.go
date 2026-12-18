package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// Pool provides a WAL-enabled concurrent read pool and a serialized single-writer connection
// so high-concurrency reads never contend on writes and writes avoid SQLITE_BUSY storms.
type Pool struct {
	Path      string
	opts      PoolOptions
	ReadDB    *sql.DB
	WriteDB   *sql.DB
	writeMu   sync.Mutex
	userMuMap sync.Map // map[string]*sync.Mutex
}

// PoolOptions configures how a StockAI SQLite database pool is opened.
type PoolOptions struct {
	BusyTimeoutMS int
	SecureDelete  bool
	MaxReadConns  int
	DevMode       bool
}

func DefaultCloudPoolOptions() PoolOptions {
	return PoolOptions{
		BusyTimeoutMS: 15000,
		SecureDelete:  true,
		MaxReadConns:  8,
	}
}

func DefaultLocalPoolOptions() PoolOptions {
	return PoolOptions{
		BusyTimeoutMS: 30000,
		SecureDelete:  false,
		MaxReadConns:  4,
	}
}

func buildDSN(path string, opts PoolOptions, readOnly bool) string {
	// modernc.org/sqlite supports _pragma query parameters applied to EVERY pooled connection.
	params := []string{
		"_pragma=foreign_keys(1)",
		fmt.Sprintf("_pragma=busy_timeout(%d)", opts.BusyTimeoutMS),
	}
	if opts.SecureDelete {
		params = append(params, "_pragma=secure_delete(1)")
	}
	if readOnly {
		params = append(params, "_pragma=query_only(1)")
	}
	return fmt.Sprintf("file:%s?%s", filepath.ToSlash(path), strings.Join(params, "&"))
}

// OpenPool opens a read/write SQLite pool with StockAI's custom write capability function registered.
func OpenPool(path string, opts PoolOptions) (*Pool, error) {
	RegisterSQLiteFunctions()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if opts.BusyTimeoutMS <= 0 {
		opts.BusyTimeoutMS = 15000
	}
	if opts.MaxReadConns <= 0 {
		opts.MaxReadConns = 4
	}

	writeDB, err := sql.Open("sqlite", buildDSN(path, opts, false))
	if err != nil {
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	ver, err := SQLiteVersion(writeDB)
	if err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	if !WalFixed(ver) && !opts.DevMode {
		_ = writeDB.Close()
		return nil, fmt.Errorf("SQLite 需要 WAL-reset 修复版本（3.51.3+、3.50.7 或 3.44.6），当前为 %s", ver)
	}

	// Verify write capability compatibility if cloud_meta already exists.
	if err := checkMinimumCapability(writeDB); err != nil {
		_ = writeDB.Close()
		return nil, err
	}

	readDB, err := sql.Open("sqlite", buildDSN(path, opts, true))
	if err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	readDB.SetMaxOpenConns(opts.MaxReadConns)
	readDB.SetMaxIdleConns(opts.MaxReadConns)

	return &Pool{
		Path:    path,
		opts:    opts,
		ReadDB:  readDB,
		WriteDB: writeDB,
	}, nil
}

// ReplaceFromFile atomically swaps the underlying SQLite file with srcBytes while holding writeMu.
func (p *Pool) ReplaceFromFile(srcBytes []byte, atomicWrite func(path string, value []byte) error) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_ = p.ReadDB.Close()
	_ = p.WriteDB.Close()
	_ = os.Remove(p.Path + "-wal")
	_ = os.Remove(p.Path + "-shm")
	if err := atomicWrite(p.Path, srcBytes); err != nil {
		return err
	}
	writeDB, err := sql.Open("sqlite", buildDSN(p.Path, p.opts, false))
	if err != nil {
		return err
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	readDB, err := sql.Open("sqlite", buildDSN(p.Path, p.opts, true))
	if err != nil {
		_ = writeDB.Close()
		return err
	}
	readDB.SetMaxOpenConns(p.opts.MaxReadConns)
	readDB.SetMaxIdleConns(p.opts.MaxReadConns)
	p.WriteDB = writeDB
	p.ReadDB = readDB
	return nil
}

func checkMinimumCapability(conn *sql.DB) error {
	var exists int
	err := conn.QueryRow(`SELECT 1 FROM sqlite_master WHERE type='table' AND name='cloud_meta'`).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var minStr string
	err = conn.QueryRow(`SELECT value FROM cloud_meta WHERE key='minimum_write_capability'`).Scan(&minStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	v, err := strconv.Atoi(minStr)
	if err == nil && v > 3 {
		return errors.New("此工作区需要更新版本，旧代码拒绝写入")
	}
	return nil
}

// Close shuts down both read and write pools cleanly.
func (p *Pool) Close() error {
	errR := p.ReadDB.Close()
	errW := p.WriteDB.Close()
	if errW != nil {
		return errW
	}
	return errR
}

// UserLock returns a per-user mutex for serializing sensitive mutations of a single user.
func (p *Pool) UserLock(uid string) *sync.Mutex {
	val, _ := p.userMuMap.LoadOrStore(uid, &sync.Mutex{})
	return val.(*sync.Mutex)
}

// WriteTx runs fn inside an atomic serialized write transaction (BEGIN IMMEDIATE).
func (p *Pool) WriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	tx, err := p.WriteDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback()
			panic(r)
		}
	}()
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// InitCloud initializes the full cloud/desktop database schema (Legacy + Cloud + Research + Sync + seed instruments).
func (p *Pool) InitCloud(ctx context.Context) error {
	ver, err := SQLiteVersion(p.WriteDB)
	if err != nil {
		return err
	}
	journalMode := "DELETE"
	if WalFixed(ver) {
		journalMode = "WAL"
	}
	if _, err := p.WriteDB.ExecContext(ctx, "PRAGMA journal_mode="+journalMode); err != nil {
		return err
	}

	return p.WriteTx(ctx, func(tx *sql.Tx) error {
		legacy := strings.Replace(LegacySchema, "PRAGMA journal_mode=WAL;", "", 1)
		if _, err := tx.ExecContext(ctx, legacy); err != nil {
			return fmt.Errorf("legacy schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, CloudSchema); err != nil {
			return fmt.Errorf("cloud schema: %w", err)
		}

		// Additive columns matching backend/cloud/store.py initialize().
		for _, alter := range []struct {
			table, col, stmt string
		}{
			{"user_watchlist", "cost_price", "ALTER TABLE user_watchlist ADD COLUMN cost_price TEXT"},
			{"user_watchlist", "quantity", "ALTER TABLE user_watchlist ADD COLUMN quantity INTEGER"},
			{"personal_jobs", "run_attempts", "ALTER TABLE personal_jobs ADD COLUMN run_attempts INTEGER NOT NULL DEFAULT 0"},
			{"personal_jobs", "next_attempt_at", "ALTER TABLE personal_jobs ADD COLUMN next_attempt_at TEXT"},
			{"site_jobs", "run_attempts", "ALTER TABLE site_jobs ADD COLUMN run_attempts INTEGER NOT NULL DEFAULT 0"},
			{"site_jobs", "next_attempt_at", "ALTER TABLE site_jobs ADD COLUMN next_attempt_at TEXT"},
		} {
			ok, err := tableHasColumn(tx, alter.table, alter.col)
			if err != nil {
				return err
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, alter.stmt); err != nil {
					return err
				}
			}
		}

		if _, err := tx.ExecContext(ctx, ResearchSchema); err != nil {
			return fmt.Errorf("research schema: %w", err)
		}
		if err := UpgradeResearchSchema(tx); err != nil {
			return fmt.Errorf("upgrade research schema: %w", err)
		}
		if err := InstallSyncTriggers(tx); err != nil {
			return fmt.Errorf("install sync triggers: %w", err)
		}

		siteID := strings.ReplaceAll(uuid.NewString(), "-", "")
		for _, kv := range [][2]string{
			{"site_id", siteID},
			{"schema_version", "1"},
			{"maintenance", "0"},
		} {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cloud_meta VALUES(?,?)`, kv[0], kv[1]); err != nil {
				return err
			}
		}

		defaultRules := `{"lot_size":100,"quantity_step":100,"price_tick":"0.01","settlement_days":1,"limit_pct":0.1,"verified":false,"source_url":""}`
		etfRules := `{"lot_size":100,"quantity_step":100,"price_tick":"0.001","settlement_days":1,"limit_pct":0.1,"verified":false,"source_url":""}`
		seeds := [][5]string{
			{"SH", "000001", "上证指数", "index", defaultRules},
			{"SZ", "399001", "深证成指", "index", defaultRules},
			{"SZ", "399006", "创业板指", "index", defaultRules},
			{"FX", "XAUUSD", "伦敦金现货", "metal", defaultRules},
			{"FX", "XAGUSD", "伦敦银现货", "metal", defaultRules},
			{"SHFE", "AU0", "沪金主力连续", "future", defaultRules},
			{"SHFE", "AG0", "沪银主力连续", "future", defaultRules},
			{"SGE", "AU99.99", "上金所 Au99.99", "metal", defaultRules},
			{"SH", "518880", "华安黄金 ETF", "etf", etfRules},
		}
		for _, s := range seeds {
			ident := s[0] + ":" + s[1]
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO instruments(id,symbol,market,name,asset_class,group_name,watched,rules_json) VALUES(?,?,?,?,?,'',0,?)`,
				ident, s[1], s[0], s[2], s[3], s[4]); err != nil {
				return err
			}
		}
		return nil
	})
}

// InitLocal initializes the legacy local-mode database schema (backend/db.py).
func (p *Pool) InitLocal(ctx context.Context) error {
	if _, err := p.WriteDB.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	return p.WriteTx(ctx, func(tx *sql.Tx) error {
		legacy := strings.Replace(LegacySchema, "PRAGMA journal_mode=WAL;", "", 1)
		_, err := tx.ExecContext(ctx, legacy)
		return err
	})
}

// InitHub initializes the independent Hub database schema (backend/hub/app.py).
func (p *Pool) InitHub(ctx context.Context) error {
	if _, err := p.WriteDB.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return err
	}
	return p.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, HubSchema)
		return err
	})
}
