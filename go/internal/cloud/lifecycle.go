package cloud

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// ErasureEvent is a single HMAC-chained account erasure record stored outside the backup tree.
type ErasureEvent struct {
	Seq        int    `json:"seq"`
	UserID     string `json:"user_id"`
	TS         string `json:"ts"`
	Previous   string `json:"previous"`
	Signature  string `json:"signature"`
	KeyVersion int    `json:"key_version"`
}

// BackupRecord is an authenticated backup entry from the independent erasure authority registry.
type BackupRecord struct {
	ID             string `json:"id"`
	CreatedAt      string `json:"created_at"`
	SiteID         string `json:"site_id"`
	SHA256         string `json:"sha256"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Size           int64  `json:"size"`
	KeyVersion     int    `json:"key_version"`
	Available      bool   `json:"available,omitempty"`
}

// ErasureJournal manages authority.sqlite3 and erasure-head.json compatible with backend/cloud/lifecycle.py.
type ErasureJournal struct {
	Store *Store
	Keys  *core.Keyring
	Path  string
	Head  string
	mu    sync.Mutex
}

// NewErasureJournal binds an ErasureJournal to store.Cfg.ErasuresDir.
func NewErasureJournal(store *Store, keys *core.Keyring) *ErasureJournal {
	return &ErasureJournal{
		Store: store,
		Keys:  keys,
		Path:  filepath.Join(store.Cfg.ErasuresDir, "authority.sqlite3"),
		Head:  filepath.Join(store.Cfg.ErasuresDir, "erasure-head.json"),
	}
}

func openAuthoritySQLite(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(15000)&_pragma=synchronous(FULL)", filepath.ToSlash(path))
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	return conn, nil
}

func (j *ErasureJournal) withTx(fn func(tx *sql.Tx) error) error {
	conn, err := openAuthoritySQLite(j.Path)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Create initializes authority.sqlite3 and erasure-head.json, refusing to overwrite existing files.
func (j *ErasureJournal) Create() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := os.Stat(j.Path); err == nil {
		return errors.New("注销权威记录已存在，不能重建或覆盖")
	}
	if _, err := os.Stat(j.Head); err == nil {
		return errors.New("注销权威记录已存在，不能重建或覆盖")
	}
	if err := os.MkdirAll(filepath.Dir(j.Path), 0o700); err != nil {
		return err
	}
	err := j.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE events(seq INTEGER PRIMARY KEY,user_id TEXT NOT NULL UNIQUE,ts TEXT NOT NULL,previous TEXT NOT NULL,signature TEXT NOT NULL,key_version INTEGER NOT NULL)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE TABLE registry(id TEXT PRIMARY KEY,payload_json TEXT NOT NULL,signature TEXT NOT NULL,key_version INTEGER NOT NULL)`); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return j.writeHead(0, "")
}

func (j *ErasureJournal) writeHead(seq int, chain string) error {
	payload := map[string]any{
		"site_id":     j.Store.SiteID,
		"seq":         seq,
		"chain":       chain,
		"key_version": j.Keys.Active,
	}
	encoded, err := core.CanonicalJSON(payload)
	if err != nil {
		return err
	}
	sig, err := j.Keys.Sign(string(encoded), 0)
	if err != nil {
		return err
	}
	payload["signature"] = sig
	full, err := core.CanonicalJSON(payload)
	if err != nil {
		return err
	}
	return core.AtomicPrivate(j.Head, full)
}

// Verify checks erasure-head.json and every event's sequence, previous link, and HMAC signature.
func (j *ErasureJournal) Verify() ([]ErasureEvent, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.verifyLocked()
}

func (j *ErasureJournal) verifyLocked() ([]ErasureEvent, error) {
	if info, err := os.Stat(j.Path); err != nil || info.IsDir() {
		return nil, errors.New("独立注销权威记录缺失；拒绝启动或恢复，不能从旧备份重建")
	}
	if info, err := os.Stat(j.Head); err != nil || info.IsDir() {
		return nil, errors.New("独立注销权威记录缺失；拒绝启动或恢复，不能从旧备份重建")
	}
	headRaw, err := os.ReadFile(j.Head)
	if err != nil {
		return nil, err
	}
	var head map[string]any
	if err := core.DecodeJSONUseNumber(headRaw, &head); err != nil {
		return nil, errors.New("注销记录的站点或签名校验失败")
	}
	headSig, okSig := head["signature"].(string)
	siteID, okSite := head["site_id"].(string)
	headSeq, okSeq := parseIntAny(head["seq"])
	headChain, okChain := head["chain"].(string)
	headKeyVer, okVer := parseIntAny(head["key_version"])
	if !okSig || !okSite || !okSeq || !okChain || !okVer {
		return nil, errors.New("注销记录的站点或签名校验失败")
	}
	if siteID != j.Store.SiteID || !verifySignedControlObject(j.Keys, headRaw, head, headSig, headKeyVer) {
		return nil, errors.New("注销记录的站点或签名校验失败")
	}

	var events []ErasureEvent
	err = j.withTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT seq,user_id,ts,previous,signature,key_version FROM events ORDER BY seq`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ev ErasureEvent
			if err := rows.Scan(&ev.Seq, &ev.UserID, &ev.TS, &ev.Previous, &ev.Signature, &ev.KeyVersion); err != nil {
				return err
			}
			events = append(events, ev)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	previous := ""
	seq := 0
	anchor := headSeq == 0 && headChain == ""
	for _, ev := range events {
		seq++
		payload, err := core.CanonicalJSON([]any{j.Store.SiteID, ev.Seq, ev.UserID, ev.TS, ev.Previous})
		if err != nil {
			return nil, errors.New("注销记录不连续或签名无效")
		}
		expectedSig, err := j.Keys.Sign(string(payload), ev.KeyVersion)
		if err != nil || ev.Seq != seq || ev.Previous != previous || !hmac.Equal([]byte(ev.Signature), []byte(expectedSig)) {
			return nil, errors.New("注销记录不连续或签名无效")
		}
		previous = ev.Signature
		if seq == headSeq && previous == headChain {
			anchor = true
		}
	}
	if seq < headSeq || !anchor {
		return nil, errors.New("注销记录被回退或缺失，拒绝恢复")
	}
	if seq > headSeq {
		if err := j.writeHead(seq, previous); err != nil {
			return nil, err
		}
	}
	return events, nil
}

// Append idempotently records an irreversible user erasure and updates erasure-head.json.
func (j *ErasureJournal) Append(uid string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	rows, err := j.verifyLocked()
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.UserID == uid {
			return nil
		}
	}
	seq := len(rows) + 1
	previous := ""
	if len(rows) > 0 {
		previous = rows[len(rows)-1].Signature
	}
	ts := core.StampUTC(time.Time{})
	payload, err := core.CanonicalJSON([]any{j.Store.SiteID, seq, uid, ts, previous})
	if err != nil {
		return err
	}
	sig, err := j.Keys.Sign(string(payload), 0)
	if err != nil {
		return err
	}
	if err := j.withTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO events(seq,user_id,ts,previous,signature,key_version) VALUES(?,?,?,?,?,?)`,
			seq, uid, ts, previous, sig, j.Keys.Active)
		return err
	}); err != nil {
		return err
	}
	return j.writeHead(seq, sig)
}

// RegisterBackup stores an authenticated backup record in the independent registry table.
func (j *ErasureJournal) RegisterBackup(id string, payload map[string]any) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	encoded, err := core.CanonicalJSON(payload)
	if err != nil {
		return err
	}
	sig, err := j.Keys.Sign(string(encoded), 0)
	if err != nil {
		return err
	}
	return j.withTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO registry(id,payload_json,signature,key_version) VALUES(?,?,?,?)`,
			id, string(encoded), sig, j.Keys.Active)
		return err
	})
}

// Backups verifies and returns all registered backups ordered newest first.
func (j *ErasureJournal) Backups() ([]BackupRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	type regRow struct {
		id, payload, sig string
		keyVer           int
	}
	var rawRows []regRow
	err := j.withTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id,payload_json,signature,key_version FROM registry`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r regRow
			if err := rows.Scan(&r.id, &r.payload, &r.sig, &r.keyVer); err != nil {
				return err
			}
			rawRows = append(rawRows, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]BackupRecord, 0, len(rawRows))
	for _, r := range rawRows {
		expectedSig, err := j.Keys.Sign(r.payload, r.keyVer)
		if err != nil || !hmac.Equal([]byte(r.sig), []byte(expectedSig)) {
			return nil, errors.New("备份注册信息签名无效")
		}
		var rec BackupRecord
		if err := json.Unmarshal([]byte(r.payload), &rec); err != nil {
			return nil, errors.New("备份注册信息格式无效")
		}
		rec.ID = r.id
		out = append(out, rec)
	}
	sort.Slice(out, func(i, k int) bool {
		return out[i].CreatedAt > out[k].CreatedAt
	})
	return out, nil
}

// PurgeUser removes a user's database rows (with cascades) and personal report/export folders.
func PurgeUser(ctx context.Context, store *Store, uid string) error {
	if err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM invitations WHERE created_by=?`, uid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE invitations SET used_by=NULL,revoked_at=COALESCE(revoked_at,?) WHERE used_by=?`, core.StampUTC(time.Time{}), uid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_profile_versions SET credential_id=NULL WHERE profile_id IN(SELECT id FROM model_profiles WHERE user_id=?)`, uid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id=?`, uid); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	for _, root := range []string{"reports", "exports"} {
		baseAbs, err := filepath.Abs(filepath.Join(store.Cfg.DataDir, root))
		if err != nil {
			return err
		}
		targetAbs, err := filepath.Abs(filepath.Join(baseAbs, uid))
		if err != nil {
			return err
		}
		if !isWithinDir(baseAbs, targetAbs) || targetAbs == baseAbs {
			return errors.New("非法的个人目录")
		}
		if err := os.RemoveAll(targetAbs); err != nil {
			return err
		}
	}
	return nil
}

// Reconcile verifies journal and purges every recorded erased user from store.
func Reconcile(ctx context.Context, store *Store, journal *ErasureJournal) (int, error) {
	rows, err := journal.Verify()
	if err != nil {
		return 0, err
	}
	store.PublishMu.Lock()
	defer store.PublishMu.Unlock()
	for _, r := range rows {
		ul := store.Pool.UserLock(r.UserID)
		ul.Lock()
		err := PurgeUser(ctx, store, r.UserID)
		ul.Unlock()
		if err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// RecoverSwap finishes or rolls back an interrupted offline directory swap before opening the DB.
func RecoverSwap(cfg Config, keys *core.Keyring) error {
	marker := filepath.Join(cfg.ErasuresDir, "pending-swap.json")
	raw, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var val map[string]any
	if err := core.DecodeJSONUseNumber(raw, &val); err != nil {
		return errors.New("离线切换记录签名无效，拒绝启动")
	}
	sig, okSig := val["signature"].(string)
	keyVer, okVer := parseIntAny(val["key_version"])
	siteID, okSite := val["site_id"].(string)
	targetStr, okT := val["target"].(string)
	oldStr, okO := val["old"].(string)
	prepStr, okP := val["prepared"].(string)
	if !okSig || !okVer || !okSite || !okT || !okO || !okP {
		return errors.New("离线切换记录签名无效，拒绝启动")
	}
	if !verifySignedControlObject(keys, raw, val, sig, keyVer) {
		return errors.New("离线切换记录签名无效，拒绝启动")
	}

	cfgDataAbs, _ := filepath.Abs(cfg.DataDir)
	targetAbs, _ := filepath.Abs(targetStr)
	oldAbs, _ := filepath.Abs(oldStr)
	prepAbs, _ := filepath.Abs(prepStr)
	prepParentBase := filepath.Base(filepath.Dir(prepAbs))
	if targetAbs != cfgDataAbs ||
		filepath.Dir(oldAbs) != filepath.Dir(targetAbs) ||
		!strings.HasPrefix(filepath.Base(oldAbs), ".stockai-replaced-"+siteID+"-") ||
		filepath.Base(prepAbs) != "prepared" ||
		filepath.Dir(filepath.Dir(prepAbs)) != filepath.Dir(targetAbs) ||
		(!strings.HasPrefix(prepParentBase, ".stockai-restore-"+siteID+"-") && !strings.HasPrefix(prepParentBase, ".stockai-migrate-"+siteID+"-")) {
		return errors.New("离线切换路径校验失败")
	}

	_, targetErr := os.Stat(targetAbs)
	_, oldErr := os.Stat(oldAbs)
	_, prepErr := os.Stat(prepAbs)

	if errors.Is(targetErr, os.ErrNotExist) {
		if oldErr == nil {
			if err := os.Rename(oldAbs, targetAbs); err != nil {
				return err
			}
		} else {
			return errors.New("当前和回滚目录均缺失，需要人工恢复")
		}
	} else if oldErr == nil {
		if prepErr == nil {
			return errors.New("离线切换目录状态不明确，拒绝清理")
		}
		if err := os.RemoveAll(oldAbs); err != nil {
			return err
		}
	}
	return os.Remove(marker)
}

// DirectorySwap records a signed pending-swap marker and atomically replaces store.Cfg.DataDir with preparedDir.
// Caller must ensure SQLite pools on both store and preparedDir are closed before calling DirectorySwap.
func DirectorySwap(store *Store, keys *core.Keyring, preparedDir string) error {
	targetAbs, err := filepath.Abs(store.Cfg.DataDir)
	if err != nil {
		return err
	}
	prepAbs, err := filepath.Abs(preparedDir)
	if err != nil {
		return err
	}
	oldAbs := filepath.Join(filepath.Dir(targetAbs), ".stockai-replaced-"+store.SiteID+"-"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	val := map[string]any{
		"target":      targetAbs,
		"old":         oldAbs,
		"prepared":    prepAbs,
		"site_id":     store.SiteID,
		"key_version": keys.Active,
	}
	canon, err := core.CanonicalJSON(val)
	if err != nil {
		return err
	}
	sig, err := keys.Sign(string(canon), 0)
	if err != nil {
		return err
	}
	val["signature"] = sig
	full, err := core.CanonicalJSON(val)
	if err != nil {
		return err
	}
	marker := filepath.Join(store.Cfg.ErasuresDir, "pending-swap.json")
	if err := core.AtomicPrivate(marker, full); err != nil {
		return err
	}
	if err := os.Rename(targetAbs, oldAbs); err != nil {
		_ = os.Remove(marker)
		return err
	}
	if err := os.Rename(prepAbs, targetAbs); err != nil {
		_ = os.Rename(oldAbs, targetAbs)
		_ = os.Remove(marker)
		return err
	}
	_ = os.RemoveAll(oldAbs)
	return os.Remove(marker)
}

// CleanStaging removes leftover plaintext staging directories under DataDir and its parent.
func CleanStaging(store *Store) error {
	dataAbs, err := filepath.Abs(store.Cfg.DataDir)
	if err != nil {
		return err
	}
	parentAbs := filepath.Dir(dataAbs)
	targets := []string{filepath.Join(dataAbs, ".staging")}
	for _, prefix := range []string{".stockai-restore-", ".stockai-migrate-"} {
		matches, _ := filepath.Glob(filepath.Join(parentAbs, prefix+store.SiteID+"-*"))
		targets = append(targets, matches...)
	}
	for _, p := range targets {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !isWithinDir(parentAbs, p) {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

// ResearchControl maintains research-authority.sqlite3 & research-head.json matching backend/cloud/research_control.py.
type ResearchControl struct {
	Store *Store
	Keys  *core.Keyring
	Path  string
	Head  string
	mu    sync.Mutex
}

// NewResearchControl opens or initializes the independent research deletion and model usage authority.
func NewResearchControl(ctx context.Context, store *Store, keys *core.Keyring) (*ResearchControl, error) {
	rc := &ResearchControl{
		Store: store,
		Keys:  keys,
		Path:  filepath.Join(store.Cfg.ErasuresDir, "research-authority.sqlite3"),
		Head:  filepath.Join(store.Cfg.ErasuresDir, "research-head.json"),
	}
	if err := os.MkdirAll(filepath.Dir(rc.Path), 0o700); err != nil {
		return nil, err
	}
	var initVal string
	initErr := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='research_authority_initialized'`).Scan(&initVal)
	initialized := initErr == nil

	_, pathErr := os.Stat(rc.Path)
	_, headErr := os.Stat(rc.Head)
	if errors.Is(pathErr, os.ErrNotExist) || errors.Is(headErr, os.ErrNotExist) {
		if initialized {
			return nil, errors.New("最新研究删除与用量权威记录缺失，拒绝恢复或调用")
		}
		if err := rc.withTx(func(tx *sql.Tx) error {
			_, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS ledger(seq INTEGER PRIMARY KEY,previous TEXT NOT NULL,payload TEXT NOT NULL,signature TEXT NOT NULL,version INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS usage(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,day TEXT NOT NULL,month TEXT NOT NULL,state TEXT NOT NULL,payload TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS ix_usage_owner ON usage(user_id,day,month,state);
CREATE TABLE IF NOT EXISTS deletions(user_id TEXT NOT NULL,kind TEXT NOT NULL,id TEXT NOT NULL,ts TEXT NOT NULL,PRIMARY KEY(user_id,kind,id));`)
			return err
		}); err != nil {
			return nil, err
		}
		if err := rc.writeHead(0, ""); err != nil {
			return nil, err
		}
	}
	if _, _, err := rc.Verify(); err != nil {
		return nil, err
	}
	if !initialized {
		if err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cloud_meta(key,value) VALUES('research_authority_initialized','1')`)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return rc, nil
}

func (rc *ResearchControl) withTx(fn func(tx *sql.Tx) error) error {
	conn, err := openAuthoritySQLite(rc.Path)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (rc *ResearchControl) writeHead(seq int, sig string) error {
	row := map[string]any{
		"site":        rc.Store.SiteID,
		"seq":         seq,
		"chain":       sig,
		"key_version": rc.Keys.Active,
	}
	canon, err := core.CanonicalJSON(row)
	if err != nil {
		return err
	}
	headSig, err := rc.Keys.Sign(string(canon), 0)
	if err != nil {
		return err
	}
	row["signature"] = headSig
	full, err := core.CanonicalJSON(row)
	if err != nil {
		return err
	}
	return core.AtomicPrivate(rc.Head, full)
}

func (rc *ResearchControl) appendLedger(tx *sql.Tx, value map[string]any) (int, string, error) {
	var lastSeq int
	var prev string
	err := tx.QueryRow(`SELECT seq,signature FROM ledger ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &prev)
	if errors.Is(err, sql.ErrNoRows) {
		lastSeq = 0
		prev = ""
	} else if err != nil {
		return 0, "", err
	}
	seq := lastSeq + 1
	encoded, err := core.CanonicalJSON(value)
	if err != nil {
		return 0, "", err
	}
	sigInput, err := core.CanonicalJSON([]any{rc.Store.SiteID, seq, prev, string(encoded)})
	if err != nil {
		return 0, "", err
	}
	sig, err := rc.Keys.Sign(string(sigInput), 0)
	if err != nil {
		return 0, "", err
	}
	if _, err := tx.Exec(`INSERT INTO ledger(seq,previous,payload,signature,version) VALUES(?,?,?,?,?)`,
		seq, prev, string(encoded), sig, rc.Keys.Active); err != nil {
		return 0, "", err
	}
	return seq, sig, nil
}

// Verify checks research-head.json and the full ledger HMAC chain, rebuilding projections if needed.
func (rc *ResearchControl) Verify() (usageCount int, deletionCount int, err error) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, err := os.Stat(rc.Head); err != nil {
		return 0, 0, errors.New("研究删除与用量权威记录缺失")
	}
	if _, err := os.Stat(rc.Path); err != nil {
		return 0, 0, errors.New("研究删除与用量权威记录缺失")
	}
	headRaw, err := os.ReadFile(rc.Head)
	if err != nil {
		return 0, 0, err
	}
	var head map[string]any
	if err := core.DecodeJSONUseNumber(headRaw, &head); err != nil {
		return 0, 0, errors.New("研究权威记录签名或站点无效")
	}
	headSig, okSig := head["signature"].(string)
	site, okSite := head["site"].(string)
	headSeq, okSeq := parseIntAny(head["seq"])
	headChain, okChain := head["chain"].(string)
	headVer, okVer := parseIntAny(head["key_version"])
	if !okSig || !okSite || !okSeq || !okChain || !okVer {
		return 0, 0, errors.New("研究权威记录签名或站点无效")
	}
	if site != rc.Store.SiteID || !verifySignedControlObject(rc.Keys, headRaw, head, headSig, headVer) {
		return 0, 0, errors.New("研究权威记录签名或站点无效")
	}

	seq := 0
	prev := ""
	anchor := headSeq == 0 && headChain == ""
	usages := map[string]map[string]any{}
	type delKey struct{ uid, kind, id string }
	deleted := map[delKey]map[string]any{}
	delSigs := map[delKey]string{}

	err = rc.withTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT seq,previous,payload,signature,version FROM ledger ORDER BY seq`)
		if err != nil {
			return err
		}
		type ledgerRow struct {
			seq, ver               int
			previous, payload, sig string
		}
		var all []ledgerRow
		for rows.Next() {
			var r ledgerRow
			if err := rows.Scan(&r.seq, &r.previous, &r.payload, &r.sig, &r.ver); err != nil {
				_ = rows.Close()
				return err
			}
			all = append(all, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, r := range all {
			seq++
			sigInput, err := core.CanonicalJSON([]any{rc.Store.SiteID, seq, prev, r.payload})
			if err != nil {
				return errors.New("研究权威记录不连续或已损坏")
			}
			expected, err := rc.Keys.Sign(string(sigInput), r.ver)
			if err != nil || r.seq != seq || r.previous != prev || !hmac.Equal([]byte(r.sig), []byte(expected)) {
				return errors.New("研究权威记录不连续或已损坏")
			}
			prev = r.sig
			var val map[string]any
			if err := core.DecodeJSONUseNumber([]byte(r.payload), &val); err != nil {
				return errors.New("研究权威记录不连续或已损坏")
			}
			switch val["type"] {
			case "usage":
				usages[val["id"].(string)] = val
			case "delete":
				k := delKey{val["user_id"].(string), val["kind"].(string), val["id"].(string)}
				deleted[k] = val
				delSigs[k] = r.sig
			case "restore":
				k := delKey{val["user_id"].(string), val["kind"].(string), val["id"].(string)}
				old, ok := deleted[k]
				if !ok || old["ts"] != val["deleted_at"] || delSigs[k] != val["deletion_signature"] {
					return errors.New("研究恢复意图与删除记录不匹配")
				}
				delete(deleted, k)
				delete(delSigs, k)
			}
			if seq == headSeq && prev == headChain {
				anchor = true
			}
		}
		if seq < headSeq || !anchor {
			return errors.New("研究权威记录被回退")
		}
		// Rebuild projections deterministically from verified ledger.
		if _, err := tx.Exec(`DELETE FROM usage`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM deletions`); err != nil {
			return err
		}
		for _, v := range usages {
			p, _ := core.CanonicalJSON(v)
			if _, err := tx.Exec(`INSERT INTO usage(id,user_id,day,month,state,payload) VALUES(?,?,?,?,?,?)`,
				v["id"], v["user_id"], v["day"], v["month"], v["state"], string(p)); err != nil {
				return err
			}
		}
		for _, v := range deleted {
			if _, err := tx.Exec(`INSERT INTO deletions(user_id,kind,id,ts) VALUES(?,?,?,?)`,
				v["user_id"], v["kind"], v["id"], v["ts"]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if seq > headSeq {
		if err := rc.writeHead(seq, prev); err != nil {
			return 0, 0, err
		}
	}
	return len(usages), len(deleted), nil
}

// Delete idempotently records an irreversible research object deletion intent.
func (rc *ResearchControl) Delete(uid, kind, ident string) error {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	var newSeq int
	var newSig string
	changed := false
	err := rc.withTx(func(tx *sql.Tx) error {
		var exists int
		err := tx.QueryRow(`SELECT 1 FROM deletions WHERE user_id=? AND kind=? AND id=?`, uid, kind, ident).Scan(&exists)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		ts := core.StampUTC(time.Time{})
		val := map[string]any{"type": "delete", "user_id": uid, "kind": kind, "id": ident, "ts": ts}
		seq, sig, err := rc.appendLedger(tx, val)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO deletions(user_id,kind,id,ts) VALUES(?,?,?,?)`, uid, kind, ident, ts); err != nil {
			return err
		}
		newSeq, newSig, changed = seq, sig, true
		return nil
	})
	if err != nil {
		return err
	}
	if changed {
		return rc.writeHead(newSeq, newSig)
	}
	return nil
}

// Reserve atomically checks daily/monthly usage caps and reserves one model call slot.
func (rc *ResearchControl) Reserve(uid, ident, profileID, purpose string, dailyCap, monthlyCap *int, at time.Time) (map[string]any, error) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if at.IsZero() {
		at = core.NowShanghai()
	} else {
		at = at.In(core.ShanghaiTZ)
	}
	day := at.Format("2006-01-02")
	month := day[:7]

	var result map[string]any
	var newSeq int
	var newSig string
	wrote := false

	err := rc.withTx(func(tx *sql.Tx) error {
		var oldPayload string
		err := tx.QueryRow(`SELECT payload FROM usage WHERE id=?`, ident).Scan(&oldPayload)
		if err == nil {
			var old map[string]any
			if err := core.DecodeJSONUseNumber([]byte(oldPayload), &old); err == nil {
				st, _ := old["state"].(string)
				if st != "reserved" && st != "released" {
					result = old
					return nil
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if dailyCap != nil {
			var cnt int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM usage WHERE user_id=? AND day=? AND state!='released' AND id!=?`, uid, day, ident).Scan(&cnt); err != nil {
				return err
			}
			if cnt >= *dailyCap {
				return NewAuthError("USAGE_LIMIT", "日调用上限已用完，未发送模型请求", 409)
			}
		}
		if monthlyCap != nil {
			var cnt int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM usage WHERE user_id=? AND month=? AND state!='released' AND id!=?`, uid, month, ident).Scan(&cnt); err != nil {
				return err
			}
			if cnt >= *monthlyCap {
				return NewAuthError("USAGE_LIMIT", "月调用上限已用完，未发送模型请求", 409)
			}
		}
		val := map[string]any{
			"type":       "usage",
			"id":         ident,
			"user_id":    uid,
			"profile_id": profileID,
			"purpose":    purpose,
			"day":        day,
			"month":      month,
			"state":      "reserved",
			"ts":         core.StampUTC(time.Time{}),
			"tokens":     nil,
		}
		seq, sig, err := rc.appendLedger(tx, val)
		if err != nil {
			return err
		}
		p, _ := core.CanonicalJSON(val)
		if _, err := tx.Exec(`INSERT INTO usage(id,user_id,day,month,state,payload) VALUES(?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET day=excluded.day,month=excluded.month,state=excluded.state,payload=excluded.payload`,
			ident, uid, day, month, "reserved", string(p)); err != nil {
			return err
		}
		result, newSeq, newSig, wrote = val, seq, sig, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if wrote {
		if err := rc.writeHead(newSeq, newSig); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// Transition updates a reserved model call to sent/received/failed/uncertain/released with verified token counts.
func (rc *ResearchControl) Transition(ident, state string, usage map[string]any) error {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	var newSeq int
	var newSig string
	wrote := false
	err := rc.withTx(func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRow(`SELECT payload FROM usage WHERE id=?`, ident).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var val map[string]any
		if err := core.DecodeJSONUseNumber([]byte(raw), &val); err != nil {
			return err
		}
		curState, _ := val["state"].(string)
		if state == "released" && curState != "reserved" && curState != "released" {
			return nil
		}
		val["state"] = state
		val["updated_at"] = core.StampUTC(time.Time{})
		if usage != nil {
			val["tokens"] = KnownTokens(usage)
		}
		seq, sig, err := rc.appendLedger(tx, val)
		if err != nil {
			return err
		}
		p, _ := core.CanonicalJSON(val)
		if _, err := tx.Exec(`UPDATE usage SET state=?,payload=? WHERE id=?`, state, string(p), ident); err != nil {
			return err
		}
		newSeq, newSig, wrote = seq, sig, true
		return nil
	})
	if err != nil {
		return err
	}
	if wrote {
		return rc.writeHead(newSeq, newSig)
	}
	return nil
}

// Reconcile verifies the research ledger and reapplies all signed deletions against target store.
func (rc *ResearchControl) Reconcile(ctx context.Context, target *Store) (int, error) {
	if target == nil {
		target = rc.Store
	}
	if _, _, err := rc.Verify(); err != nil {
		return 0, err
	}
	type delRow struct{ uid, kind, id string }
	var delRows []delRow
	err := rc.withTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT user_id,kind,id FROM deletions`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r delRow
			if err := rows.Scan(&r.uid, &r.kind, &r.id); err != nil {
				return err
			}
			delRows = append(delRows, r)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}

	target.PublishMu.Lock()
	defer target.PublishMu.Unlock()
	err = target.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, r := range delRows {
			if r.kind == "chat_session" {
				reqRows, err := tx.QueryContext(ctx, `SELECT job_id FROM assistant_requests WHERE user_id=? AND session_id=?`, r.uid, r.id)
				if err != nil {
					return err
				}
				var jobIDs []string
				for reqRows.Next() {
					var jid sql.NullString
					if err := reqRows.Scan(&jid); err != nil {
						_ = reqRows.Close()
						return err
					}
					if jid.Valid && jid.String != "" {
						jobIDs = append(jobIDs, jid.String)
					}
				}
				_ = reqRows.Close()
				for _, jid := range jobIDs {
					if _, err := tx.ExecContext(ctx, `UPDATE personal_jobs SET snapshot_json='{}',status='cancelled',error_code='SOURCE_DELETED' WHERE id=? AND user_id=?`, jid, r.uid); err != nil {
						return err
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM research_objects WHERE id=? AND user_id=? AND kind=?`, r.id, r.uid, r.kind); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET state='uncertain',error_code='DELIVERY_UNCERTAIN' WHERE state='sending'`)
		return err
	})
	if err != nil {
		return 0, err
	}
	return len(delRows), nil
}

// KnownTokens extracts verified non-negative integer token counts matching backend/cloud/research_control.py.
// Unknown or missing counts remain nil (never fabricated as 0).
func KnownTokens(usage map[string]any) any {
	if usage == nil {
		return nil
	}
	raw, hasTotal := usage["total_tokens"]
	if !hasTotal || raw == nil {
		ev, ok1 := parseNonNegInt64(usage["eval_count"])
		pe, ok2 := parseNonNegInt64(usage["prompt_eval_count"])
		if !ok1 || !ok2 {
			return nil
		}
		return ev + pe
	}
	n, ok := parseNonNegInt64(raw)
	if !ok || n > 9007199254740991 {
		return nil
	}
	return n
}

func parseNonNegInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), x >= 0
	case int64:
		return x, x >= 0
	case json.Number:
		n, err := x.Int64()
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || math.Trunc(x) != x {
			return 0, false
		}
		return int64(x), true
	default:
		return 0, false
	}
}

// verifySignedControlObject accepts both Go CanonicalJSON signatures and legacy
// Python json_text() signatures that keep the original object key order.
func verifySignedControlObject(keys *core.Keyring, raw []byte, obj map[string]any, signature string, keyVer int) bool {
	if keys == nil || signature == "" {
		return false
	}
	unsigned := make(map[string]any, len(obj))
	for k, v := range obj {
		if k == "signature" {
			continue
		}
		unsigned[k] = v
	}
	if canon, err := core.CanonicalJSON(unsigned); err == nil {
		if expected, err := keys.Sign(string(canon), keyVer); err == nil && hmac.Equal([]byte(signature), []byte(expected)) {
			return true
		}
	}
	ordered, err := core.DecodeOrderedJSON(raw)
	if err != nil {
		return false
	}
	legacy, err := ordered.WithoutKey("signature").CompactJSON()
	if err != nil {
		return false
	}
	expected, err := keys.Sign(string(legacy), keyVer)
	return err == nil && hmac.Equal([]byte(signature), []byte(expected))
}

func parseIntAny(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case float64:
		if math.Trunc(x) == x {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func isWithinDir(baseAbs, targetAbs string) bool {
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return true
}
