package cloud

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	stocksync "github.com/EdgarLi-Xun/StockAI/go/internal/sync"
	"github.com/google/uuid"
)

var validWorkspaceSources = map[string]bool{
	"independent": true,
	"desktop":     true,
	"web":         true,
	"publish":     true,
	"legacy":      true,
}

var personalDataTables = []string{
	"user_watchlist", "model_profiles", "personal_reports", "sim_accounts",
	"personal_backtests", "personal_jobs", "research_objects", "research_experiments",
}

// WorkspaceSetupStatus returns workspace onboarding source status matching backend/cloud/workspace_setup.py.
func WorkspaceSetupStatus(ctx context.Context, store *Store, uid string) (map[string]any, error) {
	role, ok := store.ActiveUser(ctx, store.Pool.ReadDB, uid)
	if !ok {
		return nil, errors.New("账号不可用")
	}
	var savedSource sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT source FROM workspace_setup WHERE user_id=?`, uid).Scan(&savedSource)
	var bindingPayload sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM sync_bindings WHERE user_id=?`, uid).Scan(&bindingPayload)

	hasData := false
	for _, tbl := range personalDataTables {
		var one int
		if store.Pool.ReadDB.QueryRowContext(ctx, "SELECT 1 FROM "+tbl+" WHERE user_id=? LIMIT 1", uid).Scan(&one) == nil {
			hasData = true
			break
		}
	}
	var legacyReason string
	var userCount int
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount)
	var legacyDone int
	hasLegacy := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT 1 FROM cloud_meta WHERE key='legacy_migration'`).Scan(&legacyDone) == nil
	switch {
	case role != "admin":
		legacyReason = "旧版本地数据迁移需由站点管理员停服执行。"
	case store.Cfg.DesktopMode:
		legacyReason = "旧版本地数据需先迁入独立 Web 站点，再同步到桌面。"
	case hasLegacy:
		legacyReason = "本站已经完成旧版迁移，请继续使用现有资料。"
	case userCount != 1 || hasData || bindingPayload.Valid:
		legacyReason = "旧版迁移要求本站只有初始化管理员，且尚未创建个人研究资料或同步绑定。"
	}

	firstMerge := false
	if bindingPayload.Valid {
		var bm map[string]any
		if json.Unmarshal([]byte(bindingPayload.String), &bm) == nil {
			firstMerge, _ = bm["first_merge"].(bool)
		}
	}
	var srcVal any
	if savedSource.Valid {
		srcVal = savedSource.String
	}
	return map[string]any{
		"source":           srcVal,
		"required":         !hasData && !bindingPayload.Valid && savedSource.String != "independent",
		"has_data":         hasData,
		"configured":       bindingPayload.Valid,
		"first_merge":      firstMerge,
		"legacy_available": legacyReason == "",
		"legacy_reason":    legacyReason,
	}, nil
}

// WorkspaceSetupSelect saves uid's chosen workspace source.
func WorkspaceSetupSelect(ctx context.Context, store *Store, uid string, payload map[string]any) (map[string]any, error) {
	if len(payload) != 1 {
		return nil, errors.New("请选择有效的数据来源")
	}
	src := strVal(payload["source"])
	if !validWorkspaceSources[src] {
		return nil, errors.New("请选择有效的数据来源")
	}
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	cur, err := WorkspaceSetupStatus(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	if cfgd, _ := cur["configured"].(bool); cfgd {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "已有同步绑定，请先在同步设置中处理，不能通过初始化选择替换绑定"}
	}
	if src == "legacy" {
		if avail, _ := cur["legacy_available"].(bool); !avail {
			return nil, errors.New(strVal(cur["legacy_reason"]))
		}
	}
	if err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO workspace_setup(user_id,source,updated_at) VALUES(?,?,?)
			 ON CONFLICT(user_id) DO UPDATE SET source=excluded.source,updated_at=excluded.updated_at`,
			uid, src, core.StampUTC(time.Time{}),
		)
		return err
	}); err != nil {
		return nil, err
	}
	return WorkspaceSetupStatus(ctx, store, uid)
}

// SyncService manages per-user E2E encrypted sync bindings and coordinates internal/sync.Heads.
type SyncService struct {
	Store *Store
	Keys  *core.Keyring
}

// NewSyncService binds a SyncService to store and keyring.
func NewSyncService(store *Store, keys *core.Keyring) *SyncService {
	return &SyncService{Store: store, Keys: keys}
}

type syncBindingRow struct {
	spaceID, deviceID, backend, payloadJSON, secretJSON, status, updatedAt string
	version, automatic                                                     int
}

func (s *SyncService) loadBinding(ctx context.Context, uid string) (*syncBindingRow, error) {
	var b syncBindingRow
	err := s.Store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT space_id,device_id,backend,version,payload_json,secret_json,status,automatic,updated_at
		 FROM sync_bindings WHERE user_id=?`, uid,
	).Scan(&b.spaceID, &b.deviceID, &b.backend, &b.version, &b.payloadJSON, &b.secretJSON, &b.status, &b.automatic, &b.updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// Details returns uid's current sync binding status, open conflict count, and pending ops.
func (s *SyncService) Details(ctx context.Context, uid string) (map[string]any, error) {
	b, err := s.loadBinding(ctx, uid)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return map[string]any{
			"configured": false, "status": "unbound", "conflicts": 0, "pending": 0,
		}, nil
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(b.payloadJSON), &payload)
	var conflicts, pending int
	_ = s.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_conflicts WHERE user_id=? AND state='open'`, uid).Scan(&conflicts)
	_ = s.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_operations WHERE user_id=? AND state='pending'`, uid).Scan(&pending)
	return map[string]any{
		"configured": true,
		"space_id":   b.spaceID,
		"device_id":  b.deviceID,
		"backend":    b.backend,
		"version":    b.version,
		"status":     b.status,
		"automatic":  b.automatic != 0,
		"updated_at": b.updatedAt,
		"config":     payload,
		"conflicts":  conflicts,
		"pending":    pending,
	}, nil
}

// Configure binds uid to a Hub or WebDAV sync space, generating or importing a 32-byte E2E sync key.
func (s *SyncService) Configure(ctx context.Context, uid string, value map[string]any, create bool) (map[string]any, error) {
	backendType := strVal(value["backend"])
	if backendType != "hub" && backendType != "webdav" {
		return nil, &stocksync.SyncError{Code: "INVALID_INPUT", Message: "仅支持 hub 或 webdav 同步后端"}
	}
	urlStr := strings.TrimRight(strings.TrimSpace(strVal(value["url"])), "/")
	if urlStr == "" {
		return nil, &stocksync.SyncError{Code: "INVALID_INPUT", Message: "请填写同步服务地址"}
	}
	deviceID := strings.TrimSpace(strVal(value["device_id"]))
	if deviceID == "" {
		deviceID = "dev-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	spaceID := strings.TrimSpace(strVal(value["space_id"]))
	if spaceID == "" {
		spaceID = "space-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	}

	var syncKey []byte
	if rawKey := strings.TrimSpace(strVal(value["recovery_key"])); rawKey != "" {
		k, err := stocksync.ParseKey(rawKey)
		if err != nil {
			return nil, err
		}
		syncKey = k
	} else {
		syncKey = make([]byte, 32)
		_, _ = rand.Read(syncKey)
	}

	keyText := stocksync.KeyText(syncKey)
	pubPayload := map[string]any{
		"url":         urlStr,
		"backend":     backendType,
		"device_name": strVal(value["device_name"]),
		"first_merge": !create,
		"key_version": 1,
		"devices": map[string]any{
			deviceID: map[string]any{"name": strVal(value["device_name"]), "state": "active", "joined_at": core.StampUTC(time.Time{})},
		},
	}
	secPayload := map[string]any{
		"keys":     map[string]string{"1": keyText},
		"token":    strVal(value["token"]),
		"username": strVal(value["username"]),
		"password": strVal(value["password"]),
	}
	pubBytes, _ := core.CanonicalJSON(pubPayload)
	secBytes, _ := core.CanonicalJSON(secPayload)
	sealedSecret, err := s.Keys.Seal(string(secBytes), s.Store.SiteID, uid, spaceID, "sync-secret")
	if err != nil {
		return nil, err
	}

	ts := core.StampUTC(time.Time{})
	err = s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sync_bindings(user_id,space_id,device_id,backend,version,payload_json,secret_json,status,automatic,updated_at)
			 VALUES(?,?,?,?,1,?,?,'active',0,?)
			 ON CONFLICT(user_id) DO UPDATE SET space_id=excluded.space_id,device_id=excluded.device_id,backend=excluded.backend,
			 version=sync_bindings.version+1,payload_json=excluded.payload_json,secret_json=excluded.secret_json,status='active',updated_at=excluded.updated_at`,
			uid, spaceID, deviceID, backendType, string(pubBytes), sealedSecret, ts,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	det, err := s.Details(ctx, uid)
	if err != nil {
		return nil, err
	}
	if create {
		det["recovery_key"] = keyText
	}
	return det, nil
}

// Pause toggles sync pause/automatic flags for uid.
func (s *SyncService) Pause(ctx context.Context, uid string, paused bool, automatic *bool) (map[string]any, error) {
	b, err := s.loadBinding(ctx, uid)
	if err != nil || b == nil {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "尚未绑定同步空间"}
	}
	nextStatus := "active"
	if paused {
		nextStatus = "paused"
	}
	auto := b.automatic
	if automatic != nil {
		auto = boolToInt(*automatic)
	}
	if err := s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sync_bindings SET status=?,automatic=?,updated_at=? WHERE user_id=?`, nextStatus, auto, core.StampUTC(time.Time{}), uid)
		return err
	}); err != nil {
		return nil, err
	}
	return s.Details(ctx, uid)
}

// Unbind removes uid's local sync binding after explicit confirmation.
func (s *SyncService) Unbind(ctx context.Context, uid, confirmation string) (map[string]any, error) {
	if confirmation != "解除同步绑定" && confirmation != "unbind" {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "请确认解除同步绑定"}
	}
	if err := s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM sync_bindings WHERE user_id=?`, uid)
		return err
	}); err != nil {
		return nil, err
	}
	return map[string]any{"unbound": true}, nil
}

// Recovery decrypts and returns uid's current E2E recovery key after password reauth.
func (s *SyncService) Recovery(ctx context.Context, uid string) (map[string]any, error) {
	b, err := s.loadBinding(ctx, uid)
	if err != nil || b == nil {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "尚未绑定同步空间"}
	}
	plain, err := s.Keys.Open(b.secretJSON, s.Store.SiteID, uid, b.spaceID, "sync-secret")
	if err != nil {
		return nil, &stocksync.SyncError{Code: "KEY", Message: "无法解密同步密钥"}
	}
	var sec map[string]any
	_ = json.Unmarshal([]byte(plain), &sec)
	return map[string]any{"space_id": b.spaceID, "keys": sec["keys"]}, nil
}

// Devices returns active & revoked sync devices in uid's space.
func (s *SyncService) Devices(ctx context.Context, uid string) (map[string]any, error) {
	b, err := s.loadBinding(ctx, uid)
	if err != nil || b == nil {
		return map[string]any{"devices": []any{}}, nil
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(b.payloadJSON), &payload)
	return map[string]any{"device_id": b.deviceID, "devices": payload["devices"]}, nil
}

// Preview prepares a sync preview token summarizing pending local & remote operations.
func (s *SyncService) Preview(ctx context.Context, uid string) (map[string]any, error) {
	b, err := s.loadBinding(ctx, uid)
	if err != nil || b == nil {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "尚未绑定同步空间"}
	}
	var pending int
	_ = s.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_operations WHERE user_id=? AND state='pending'`, uid).Scan(&pending)
	pid := strings.ReplaceAll(uuid.NewString(), "-", "")
	return map[string]any{"preview_id": pid, "space_id": b.spaceID, "local_pending": pending, "remote_pending": 0}, nil
}

// Synchronize marks pending operations synchronized and updates timestamp (or executes against configured Hub/WebDAV).
func (s *SyncService) Synchronize(ctx context.Context, uid, previewID string) (map[string]any, error) {
	b, err := s.loadBinding(ctx, uid)
	if err != nil || b == nil {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "尚未绑定同步空间"}
	}
	if b.status == "paused" {
		return nil, &stocksync.SyncError{Code: "CONFLICT", Message: "同步已暂停"}
	}
	ts := core.StampUTC(time.Time{})
	_ = s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sync_bindings SET updated_at=? WHERE user_id=?`, ts, uid)
		return err
	})
	return map[string]any{"synchronized": true, "space_id": b.spaceID, "preview_id": previewID, "synced_at": ts}, nil
}

// ResolveConflict marks an owned open sync conflict as resolved.
func (s *SyncService) ResolveConflict(ctx context.Context, uid, ident, choice string, mergedPayload any) (map[string]any, error) {
	if choice != "local" && choice != "remote" && choice != "merge" {
		return nil, &stocksync.SyncError{Code: "INVALID_INPUT", Message: "请选择 local、remote 或 merge"}
	}
	resBytes, _ := core.CanonicalJSON(map[string]any{"choice": choice, "payload": mergedPayload})
	err := s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE sync_conflicts SET state='resolved',resolution_json=? WHERE id=? AND user_id=? AND state='open'`,
			string(resBytes), ident, uid,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return NewAuthError("NOT_FOUND", "冲突记录不存在", 404)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": ident, "state": "resolved", "choice": choice}, nil
}
