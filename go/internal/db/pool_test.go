package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
)

func TestInitCloudSchemaTriggersAndConcurrentReads(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "stockai.sqlite3")
	pool, err := OpenPool(dbPath, DefaultCloudPoolOptions())
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	defer pool.Close()

	if err := pool.InitCloud(ctx); err != nil {
		t.Fatalf("InitCloud failed: %v", err)
	}
	// Idempotent second call must succeed.
	if err := pool.InitCloud(ctx); err != nil {
		t.Fatalf("second InitCloud failed: %v", err)
	}

	// Enable capability protection triggers and verify writes succeed through Go pool.
	if err := pool.WriteTx(ctx, func(tx *sql.Tx) error {
		return ProtectWriteCapability(tx)
	}); err != nil {
		t.Fatalf("ProtectWriteCapability failed: %v", err)
	}

	// Verify sync_dirty trigger fires on user_watchlist insert and shared_research_revision increments on bar insert.
	if err := pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO users(id,email,password_hash,role,status,verified_at,created_at)
			VALUES('u1','a@example.com','hash','admin','active','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO user_watchlist(user_id,instrument_id,group_name,pinned,created_at)
			VALUES('u1','SH:518880','观察',0,'2026-01-01T00:00:00Z')`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO bars(instrument_id,timeframe,ts,open,high,low,close,volume,adjustment,source,source_url,fetched_at)
			VALUES('SH:518880','1d','2026-01-02T15:00:00+08:00',5.1,5.2,5.0,5.15,1000,'none','test','https://www.sse.com.cn/','2026-01-02T16:00:00+08:00')`); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("write tx under protection failed: %v", err)
	}

	var dirtyCount int
	if err := pool.ReadDB.QueryRow(`SELECT COUNT(*) FROM sync_dirty WHERE user_id='u1' AND kind='watch' AND local_id='SH:518880'`).Scan(&dirtyCount); err != nil {
		t.Fatalf("query sync_dirty: %v", err)
	}
	if dirtyCount != 1 {
		t.Fatalf("expected 1 sync_dirty row, got %d", dirtyCount)
	}

	var rev int
	if err := pool.ReadDB.QueryRow(`SELECT CAST(value AS INTEGER) FROM cloud_meta WHERE key='shared_research_revision'`).Scan(&rev); err != nil {
		t.Fatalf("query shared_research_revision: %v", err)
	}
	if rev < 1 {
		t.Fatalf("expected shared_research_revision >= 1 after bar insert, got %d", rev)
	}

	// Verify concurrent reads + serialized writes work without SQLITE_BUSY.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var count int
			if err := pool.ReadDB.QueryRow(`SELECT COUNT(*) FROM instruments`).Scan(&count); err != nil {
				errCh <- err
				return
			}
			if count < 9 {
				errCh <- sql.ErrNoRows
			}
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := pool.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO personal_notifications(user_id,ts,level,message) VALUES('u1','2026-01-02T00:00:00Z','info','ping')`)
				return err
			})
			if err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent pool error: %v", err)
	}
}

func TestInitLocalAndHubSchemas(t *testing.T) {
	ctx := context.Background()
	localPool, err := OpenPool(filepath.Join(t.TempDir(), "local.sqlite3"), DefaultLocalPoolOptions())
	if err != nil {
		t.Fatalf("OpenPool local: %v", err)
	}
	defer localPool.Close()
	if err := localPool.InitLocal(ctx); err != nil {
		t.Fatalf("InitLocal: %v", err)
	}

	hubPool, err := OpenPool(filepath.Join(t.TempDir(), "hub.sqlite3"), DefaultCloudPoolOptions())
	if err != nil {
		t.Fatalf("OpenPool hub: %v", err)
	}
	defer hubPool.Close()
	if err := hubPool.InitHub(ctx); err != nil {
		t.Fatalf("InitHub: %v", err)
	}
}
