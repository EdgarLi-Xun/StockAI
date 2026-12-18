package cloud

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
)

// Config configures a StockAI Cloud / Desktop workspace.
type Config struct {
	DataDir      string
	ErasuresDir  string
	KeyFile      string
	AgeRecipient string
	PublicURL    string
	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string
	SMTPStartTLS bool
	DevMode      bool
}

// Store wraps the SQLite pool and workspace-level locks for Cloud / Desktop mode.
type Store struct {
	Cfg       Config
	Pool      *db.Pool
	SiteID    string
	PublishMu sync.Mutex
}

// DBPath returns the canonical path to stockai.sqlite3 inside Cfg.DataDir.
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "stockai.sqlite3")
}

// OpenStore opens the SQLite pool for cfg and loads site_id if cloud_meta is already initialized.
func OpenStore(ctx context.Context, cfg Config) (*Store, error) {
	opts := db.DefaultCloudPoolOptions()
	opts.DevMode = cfg.DevMode
	pool, err := db.OpenPool(cfg.DBPath(), opts)
	if err != nil {
		return nil, err
	}
	s := &Store{
		Cfg:  cfg,
		Pool: pool,
	}
	_ = s.loadSiteID(ctx)
	return s, nil
}

// Initialize creates or upgrades the full cloud/desktop/research/sync schema and ensures SiteID is loaded.
func (s *Store) Initialize(ctx context.Context) error {
	if err := s.Pool.InitCloud(ctx); err != nil {
		return err
	}
	return s.loadSiteID(ctx)
}

func (s *Store) loadSiteID(ctx context.Context) error {
	var siteID string
	err := s.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='site_id'`).Scan(&siteID)
	if err != nil {
		return err
	}
	s.SiteID = siteID
	return nil
}

// Close closes the underlying SQLite read/write pools.
func (s *Store) Close() error {
	if s.Pool == nil {
		return nil
	}
	err := s.Pool.Close()
	s.Pool = nil
	return err
}

// Reopen reopens the SQLite pool after an offline directory swap.
func (s *Store) Reopen(ctx context.Context) error {
	if s.Pool != nil {
		_ = s.Pool.Close()
		s.Pool = nil
	}
	opts := db.DefaultCloudPoolOptions()
	opts.DevMode = s.Cfg.DevMode
	pool, err := db.OpenPool(s.Cfg.DBPath(), opts)
	if err != nil {
		return err
	}
	s.Pool = pool
	return s.loadSiteID(ctx)
}

// Audit appends an entry to admin_actions matching backend/cloud/store.py Store.audit().
func (s *Store) Audit(ctx context.Context, actorID, action, targetID string) error {
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO admin_actions(actor_id,action,target_id,ts) VALUES(?,?,?,?)`,
			actorID, action, targetID, core.StampUTC(core.NowShanghai()),
		)
		return err
	})
}

// AuthError mirrors backend/cloud/auth.py AuthError for structured HTTP error codes.
type AuthError struct {
	Code    string
	Message string
	Status  int
}

func (e *AuthError) Error() string {
	return e.Message
}

func NewAuthError(code, msg string, status int) *AuthError {
	if status == 0 {
		status = 400
	}
	return &AuthError{Code: code, Message: msg, Status: status}
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
