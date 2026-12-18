package cloud

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// RestoreResult summarizes a completed offline restore matching backend/cloud/backups.py restore().
type RestoreResult struct {
	Restored           string `json:"restored"`
	RestorePoint       string `json:"restore_point"`
	ErasedUsersApplied int    `json:"erased_users_applied"`
	ReconnectRequired  bool   `json:"reconnect_required"`
}

// SafeRelativeFile validates a POSIX relative archive member path and resolves it strictly inside root.
func SafeRelativeFile(root, relPosix string) (string, error) {
	if relPosix == "" || strings.HasPrefix(relPosix, "/") || strings.Contains(relPosix, "\\") || strings.Contains(relPosix, ":") {
		return "", errors.New("备份清单含有非法路径")
	}
	for _, seg := range strings.Split(relPosix, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("备份清单含有非法路径")
		}
	}
	cleaned := path.Clean(relPosix)
	if cleaned == "." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return "", errors.New("备份清单含有非法路径")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	targetAbs, err := filepath.Abs(filepath.Join(rootAbs, filepath.FromSlash(cleaned)))
	if err != nil {
		return "", err
	}
	if !isWithinDir(rootAbs, targetAbs) || targetAbs == rootAbs {
		return "", errors.New("备份路径越界")
	}
	return targetAbs, nil
}

// TableCounts enumerates all non-internal SQLite tables and returns exact row counts.
func TableCounts(ctx context.Context, conn *sql.DB) (map[string]int64, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !isSafeIdentifier(name) {
			_ = rows.Close()
			return nil, errors.New("数据库表名不合法")
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	counts := make(map[string]int64, len(names))
	for _, name := range names {
		var n int64
		if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, name)).Scan(&n); err != nil {
			return nil, err
		}
		counts[name] = n
	}
	return counts, nil
}

func isSafeIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PruneBackups removes encrypted .age backups older than 30 days based on registered timestamps.
func PruneBackups(store *Store, journal *ErasureJournal) error {
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
	rows, err := journal.Backups()
	if err != nil {
		return err
	}
	for _, r := range rows {
		created, err := core.ParseISO8601(r.CreatedAt, time.UTC)
		if err != nil {
			continue
		}
		if created.Before(cutoff) {
			_ = os.Remove(filepath.Join(store.Cfg.DataDir, "backups", r.ID+".age"))
		}
	}
	return nil
}

// CreateEncryptedBackup creates a consistent VACUUM INTO snapshot + archived reports + manifest.json,
// packages them into a ZIP, encrypts with native Go age (filippo.io/age), and registers in ErasureJournal.
func CreateEncryptedBackup(ctx context.Context, store *Store, keys *core.Keyring, journal *ErasureJournal, ctrl *ResearchControl) (BackupRecord, error) {
	if !strings.HasPrefix(strings.TrimSpace(store.Cfg.AgeRecipient), "age1") {
		return BackupRecord{}, errors.New("尚未配置 age 备份接收公钥")
	}
	erased, err := journal.Verify()
	if err != nil {
		return BackupRecord{}, err
	}
	if ctrl != nil {
		if _, _, err := ctrl.Verify(); err != nil {
			return BackupRecord{}, err
		}
	}

	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	stagingDir := filepath.Join(store.Cfg.DataDir, ".staging")
	outputDir := filepath.Join(store.Cfg.DataDir, "backups")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return BackupRecord{}, err
	}
	if err := os.MkdirAll(outputDir, 0o700); err != nil {
		return BackupRecord{}, err
	}
	tmpRoot, err := os.MkdirTemp(stagingDir, "backup-*")
	if err != nil {
		return BackupRecord{}, err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	snapshotPath := filepath.Join(tmpRoot, "stockai.sqlite3")
	var tables map[string]int64
	var siteID string

	err = func() error {
		store.PublishMu.Lock()
		defer store.PublishMu.Unlock()

		// VACUUM INTO creates a clean, consistent, WAL-free snapshot safely while WAL readers proceed.
		if _, err := store.Pool.WriteDB.ExecContext(ctx, `VACUUM INTO ?`, snapshotPath); err != nil {
			return fmt.Errorf("vacuum snapshot: %w", err)
		}
		snapDB, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=busy_timeout(15000)", filepath.ToSlash(snapshotPath)))
		if err != nil {
			return err
		}
		defer func() { _ = snapDB.Close() }()
		if _, err := snapDB.ExecContext(ctx, `PRAGMA journal_mode=DELETE`); err != nil {
			return err
		}
		tables, err = TableCounts(ctx, snapDB)
		if err != nil {
			return err
		}
		if err := snapDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='site_id'`).Scan(&siteID); err != nil {
			return err
		}
		rows, err := snapDB.QueryContext(ctx, `SELECT markdown_path,html_path FROM personal_reports`)
		if err != nil {
			return err
		}
		var relPaths []string
		for rows.Next() {
			var md, html string
			if err := rows.Scan(&md, &html); err != nil {
				_ = rows.Close()
				return err
			}
			relPaths = append(relPaths, filepath.ToSlash(md), filepath.ToSlash(html))
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, rel := range relPaths {
			src, err := SafeRelativeFile(store.Cfg.DataDir, rel)
			if err != nil {
				return err
			}
			info, err := os.Lstat(src)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return errors.New("归档报告文件缺失或不是普通文件")
			}
			dst, err := SafeRelativeFile(tmpRoot, rel)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			if err := copyRegularFile(src, dst); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		return BackupRecord{}, err
	}

	// Walk tmpRoot to hash every included file.
	listed := map[string]string{}
	var fileList []string
	err = filepath.WalkDir(tmpRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(tmpRoot, p)
		if err != nil {
			return err
		}
		relPosix := filepath.ToSlash(rel)
		h, err := fileSHA256(p)
		if err != nil {
			return err
		}
		listed[relPosix] = h
		fileList = append(fileList, relPosix)
		return nil
	})
	if err != nil {
		return BackupRecord{}, err
	}
	sort.Strings(fileList)

	createdAt := core.StampUTC(time.Time{})
	manifest := map[string]any{
		"format":                  "stockai-cloud/1",
		"id":                      ident,
		"site_id":                 siteID,
		"created_at":              createdAt,
		"counts":                  tables,
		"files":                   listed,
		"erasure_seq_at_snapshot": len(erased),
	}
	manifestBytes, err := core.CanonicalJSON(manifest)
	if err != nil {
		return BackupRecord{}, err
	}
	manifestHashSum := sha256.Sum256(manifestBytes)
	manifestSHA := hex.EncodeToString(manifestHashSum[:])

	// Build ZIP archive in memory (or staging buffer) and encrypt natively with age.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	for _, name := range fileList {
		src, err := SafeRelativeFile(tmpRoot, name)
		if err != nil {
			_ = zw.Close()
			return BackupRecord{}, err
		}
		w, err := zw.Create(name)
		if err != nil {
			_ = zw.Close()
			return BackupRecord{}, err
		}
		f, err := os.Open(src)
		if err != nil {
			_ = zw.Close()
			return BackupRecord{}, err
		}
		_, copyErr := io.Copy(w, f)
		_ = f.Close()
		if copyErr != nil {
			_ = zw.Close()
			return BackupRecord{}, copyErr
		}
	}
	mw, err := zw.Create("manifest.json")
	if err != nil {
		_ = zw.Close()
		return BackupRecord{}, err
	}
	if _, err := mw.Write(manifestBytes); err != nil {
		_ = zw.Close()
		return BackupRecord{}, err
	}
	if err := zw.Close(); err != nil {
		return BackupRecord{}, err
	}

	cipherBytes, err := core.AgeEncrypt(store.Cfg.AgeRecipient, zipBuf.Bytes())
	if err != nil {
		return BackupRecord{}, fmt.Errorf("age 加密失败；未发布备份: %w", err)
	}
	finalPath := filepath.Join(outputDir, ident+".age")
	if err := core.AtomicPrivate(finalPath, cipherBytes); err != nil {
		return BackupRecord{}, err
	}
	finalSHA, err := fileSHA256(finalPath)
	if err != nil {
		return BackupRecord{}, err
	}
	recMap := map[string]any{
		"created_at":      createdAt,
		"site_id":         siteID,
		"sha256":          finalSHA,
		"manifest_sha256": manifestSHA,
		"size":            int64(len(cipherBytes)),
		"key_version":     keys.Active,
	}
	if err := journal.RegisterBackup(ident, recMap); err != nil {
		return BackupRecord{}, err
	}
	_ = PruneBackups(store, journal)
	return BackupRecord{
		ID:             ident,
		CreatedAt:      createdAt,
		SiteID:         siteID,
		SHA256:         finalSHA,
		ManifestSHA256: manifestSHA,
		Size:           int64(len(cipherBytes)),
		KeyVersion:     keys.Active,
		Available:      true,
	}, nil
}

// ListBackups returns all registered backups annotated with whether the encrypted .age file exists.
func ListBackups(store *Store, journal *ErasureJournal) ([]BackupRecord, error) {
	rows, err := journal.Backups()
	if err != nil {
		return nil, err
	}
	for i := range rows {
		info, err := os.Stat(filepath.Join(store.Cfg.DataDir, "backups", rows[i].ID+".age"))
		rows[i].Available = err == nil && !info.IsDir()
	}
	return rows, nil
}

// RegisteredBackup verifies a backup ID exists in the journal and its ciphertext SHA-256 matches.
func RegisteredBackup(store *Store, journal *ErasureJournal, id string) (string, BackupRecord, error) {
	rows, err := journal.Backups()
	if err != nil {
		return "", BackupRecord{}, err
	}
	var matched *BackupRecord
	for i := range rows {
		if rows[i].ID == id {
			matched = &rows[i]
			break
		}
	}
	if matched == nil {
		return "", BackupRecord{}, errors.New("备份不存在或密文摘要不匹配")
	}
	p := filepath.Join(store.Cfg.DataDir, "backups", id+".age")
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return "", BackupRecord{}, errors.New("备份不存在或密文摘要不匹配")
	}
	gotSHA, err := fileSHA256(p)
	if err != nil || gotSHA != matched.SHA256 {
		return "", BackupRecord{}, errors.New("备份不存在或密文摘要不匹配")
	}
	return p, *matched, nil
}

// RestoreEncryptedBackup decrypts, verifies, sanitizes, reapplies ErasureJournal + ResearchControl,
// and atomically swaps store.Cfg.DataDir. Caller must hold the exclusive service ProcessLock.
func RestoreEncryptedBackup(ctx context.Context, store *Store, keys *core.Keyring, journal *ErasureJournal, ctrl *ResearchControl, id string, identityPath string) (RestoreResult, error) {
	erased, err := journal.Verify()
	if err != nil {
		return RestoreResult{}, err
	}
	encPath, rec, err := RegisteredBackup(store, journal, id)
	if err != nil {
		return RestoreResult{}, err
	}
	idBytes, err := os.ReadFile(identityPath)
	if err != nil {
		return RestoreResult{}, errors.New("需要本地 age 解密身份文件")
	}
	// Always capture a safety restore point before mutating the active workspace.
	restorePoint, err := CreateEncryptedBackup(ctx, store, keys, journal, ctrl)
	if err != nil {
		return RestoreResult{}, err
	}

	parent := filepath.Dir(store.Cfg.DataDir)
	workDir, err := os.MkdirTemp(parent, ".stockai-restore-"+store.SiteID+"-*")
	if err != nil {
		return RestoreResult{}, err
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	prepared := filepath.Join(workDir, "prepared")
	if err := os.MkdirAll(prepared, 0o700); err != nil {
		return RestoreResult{}, err
	}

	cipherBytes, err := os.ReadFile(encPath)
	if err != nil {
		return RestoreResult{}, err
	}
	zipBytes, err := core.AgeDecrypt(string(idBytes), cipherBytes)
	if err != nil {
		return RestoreResult{}, errors.New("age 解密失败，当前数据未被替换")
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return RestoreResult{}, errors.New("备份归档损坏")
	}

	seen := make(map[string]struct{}, len(zr.File))
	var totalSize uint64
	fileMap := make(map[string]*zip.File, len(zr.File))
	for _, zf := range zr.File {
		if _, dup := seen[zf.Name]; dup {
			return RestoreResult{}, errors.New("备份清单重复或超出安全大小限制")
		}
		seen[zf.Name] = struct{}{}
		totalSize += zf.UncompressedSize64
		if len(seen) > 100000 || totalSize > 2*1024*1024*1024 {
			return RestoreResult{}, errors.New("备份清单重复或超出安全大小限制")
		}
		if _, err := SafeRelativeFile(prepared, zf.Name); err != nil {
			return RestoreResult{}, err
		}
		if zf.FileInfo().IsDir() || zf.Mode()&os.ModeSymlink != 0 {
			return RestoreResult{}, errors.New("备份只能包含清单内的普通文件")
		}
		fileMap[zf.Name] = zf
	}

	manifestFile, ok := fileMap["manifest.json"]
	if !ok {
		return RestoreResult{}, errors.New("备份缺少清单文件")
	}
	manifestRaw, err := readZipFile(manifestFile)
	if err != nil {
		return RestoreResult{}, err
	}
	mSum := sha256.Sum256(manifestRaw)
	if hex.EncodeToString(mSum[:]) != rec.ManifestSHA256 {
		return RestoreResult{}, errors.New("清单摘要与受控登记不一致")
	}
	var manifest struct {
		Format string            `json:"format"`
		ID     string            `json:"id"`
		SiteID string            `json:"site_id"`
		Counts map[string]int64  `json:"counts"`
		Files  map[string]string `json:"files"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return RestoreResult{}, errors.New("备份格式、站点或标识不匹配")
	}
	if manifest.Format != "stockai-cloud/1" || manifest.SiteID != store.SiteID || manifest.ID != id {
		return RestoreResult{}, errors.New("备份格式、站点或标识不匹配")
	}
	if len(fileMap) != len(manifest.Files)+1 {
		return RestoreResult{}, errors.New("备份文件与清单不一致")
	}
	for name, expectedSHA := range manifest.Files {
		if name != "stockai.sqlite3" && !strings.HasPrefix(name, "reports/") {
			return RestoreResult{}, errors.New("清单包含不允许恢复的文件")
		}
		zf, ok := fileMap[name]
		if !ok {
			return RestoreResult{}, errors.New("备份文件与清单不一致")
		}
		data, err := readZipFile(zf)
		if err != nil {
			return RestoreResult{}, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != expectedSHA {
			return RestoreResult{}, errors.New("备份文件校验和不匹配")
		}
		dst, err := SafeRelativeFile(prepared, name)
		if err != nil {
			return RestoreResult{}, err
		}
		if err := core.AtomicPrivate(dst, data); err != nil {
			return RestoreResult{}, err
		}
	}

	// Open trial Store on prepared directory and verify integrity, FK, counts, and site_id.
	trialCfg := store.Cfg
	trialCfg.DataDir = prepared
	trial, err := OpenStore(ctx, trialCfg)
	if err != nil {
		return RestoreResult{}, err
	}
	closedTrial := false
	defer func() {
		if !closedTrial {
			_ = trial.Close()
		}
	}()

	var integrity string
	if err := trial.Pool.ReadDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return RestoreResult{}, errors.New("数据库完整性、外键或记录数量核验失败")
	}
	if fkBad, err := hasForeignKeyViolations(ctx, trial.Pool.ReadDB); err != nil || fkBad {
		return RestoreResult{}, errors.New("数据库完整性、外键或记录数量核验失败")
	}
	gotCounts, err := TableCounts(ctx, trial.Pool.ReadDB)
	if err != nil || !equalCounts(gotCounts, manifest.Counts) {
		return RestoreResult{}, errors.New("数据库完整性、外键或记录数量核验失败")
	}
	var dbSiteID string
	if err := trial.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='site_id'`).Scan(&dbSiteID); err != nil || dbSiteID != store.SiteID {
		return RestoreResult{}, errors.New("数据库站点标识不匹配")
	}

	// Forward-initialize any additive tables after verifying original snapshot counts.
	if err := trial.Initialize(ctx); err != nil {
		return RestoreResult{}, err
	}
	if ctrl != nil {
		if _, err := ctrl.Reconcile(ctx, trial); err != nil {
			return RestoreResult{}, err
		}
	}
	// Re-apply every recorded irreversible erasure from independent authority!
	for _, ev := range erased {
		if err := PurgeUser(ctx, trial, ev.UserID); err != nil {
			return RestoreResult{}, err
		}
	}

	// Sanitize sessions, credentials, in-flight jobs, alerts, and automatic AI flags.
	referenced := map[string]struct{}{}
	ts := core.StampUTC(time.Time{})
	err = trial.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, tbl := range []string{"sessions", "auth_tokens", "mail_outbox", "reauth_grants", "user_schedule_checks"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_credentials SET envelope_json=NULL,key_hint='',revoked_at=?`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_profiles SET needs_reconnect=1`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE personal_jobs SET status='cancelled',error_code='RESTORE_REQUIRES_REVIEW',finished_at=? WHERE status IN('queued','running')`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_calls SET phase='uncertain',error_code='UNCERTAIN_TIMEOUT' WHERE phase IN('prepared','sent')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE site_jobs SET status='failed',error_code='RESTORE_REQUIRES_REVIEW' WHERE status IN('queued','running')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE assistant_requests SET status='interrupted',error_code='RESTORE_REQUIRES_REVIEW' WHERE status IN('queued','running','validating')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE research_experiments SET status='interrupted',error_code='RESTORE_REQUIRES_REVIEW' WHERE status IN('queued','running')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET state='uncertain',error_code='RESTORE_REQUIRES_REVIEW' WHERE state IN('queued','retry','sending')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE alert_events SET state='restore_review' WHERE state IN('pending','pending_dnd')`); err != nil {
			return err
		}

		// Disable restored alert rules with explicit review reason.
		type alertRow struct {
			id, uid, payload string
			ver              int
		}
		aRows, err := tx.QueryContext(ctx, `SELECT id,user_id,version,payload_json FROM research_objects WHERE kind='alert'`)
		if err != nil {
			return err
		}
		var alerts []alertRow
		for aRows.Next() {
			var a alertRow
			if err := aRows.Scan(&a.id, &a.uid, &a.ver, &a.payload); err != nil {
				_ = aRows.Close()
				return err
			}
			alerts = append(alerts, a)
		}
		_ = aRows.Close()
		for _, a := range alerts {
			var data map[string]any
			if err := core.DecodeJSONUseNumber([]byte(a.payload), &data); err != nil {
				data = map[string]any{}
			}
			data["enabled"] = false
			data["pause_reason"] = "RESTORE_REQUIRES_REVIEW"
			nextVer := a.ver + 1
			enc, err := core.CanonicalJSON(data)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE research_objects SET status='disabled',version=?,updated_at=?,payload_json=? WHERE id=? AND user_id=?`,
				nextVer, ts, string(enc), a.id, a.uid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO research_versions(object_id,user_id,version,created_at,payload_json) VALUES(?,?,?,?,?)`,
				a.id, a.uid, nextVer, ts, string(enc)); err != nil {
				return err
			}
		}

		// Disable automatic_ai on restored user settings.
		type settingRow struct{ uid, payload string }
		sRows, err := tx.QueryContext(ctx, `SELECT user_id,payload_json FROM user_settings`)
		if err != nil {
			return err
		}
		var settings []settingRow
		for sRows.Next() {
			var sr settingRow
			if err := sRows.Scan(&sr.uid, &sr.payload); err != nil {
				_ = sRows.Close()
				return err
			}
			settings = append(settings, sr)
		}
		_ = sRows.Close()
		for _, sr := range settings {
			var p map[string]any
			if err := core.DecodeJSONUseNumber([]byte(sr.payload), &p); err != nil {
				p = map[string]any{}
			}
			p["automatic_ai"] = false
			enc, err := core.CanonicalJSON(p)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE user_settings SET payload_json=? WHERE user_id=?`, string(enc), sr.uid); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `UPDATE cloud_meta SET value='0' WHERE key='maintenance'`); err != nil {
			return err
		}

		rRows, err := tx.QueryContext(ctx, `SELECT markdown_path,html_path FROM personal_reports`)
		if err != nil {
			return err
		}
		for rRows.Next() {
			var md, html string
			if err := rRows.Scan(&md, &html); err != nil {
				_ = rRows.Close()
				return err
			}
			referenced[filepath.ToSlash(md)] = struct{}{}
			referenced[filepath.ToSlash(html)] = struct{}{}
		}
		_ = rRows.Close()
		return nil
	})
	if err != nil {
		return RestoreResult{}, err
	}
	if fkBad, err := hasForeignKeyViolations(ctx, trial.Pool.ReadDB); err != nil || fkBad {
		return RestoreResult{}, errors.New("注销清理后外键校验失败")
	}

	// Remove any report files orphaned by erased users, and verify all surviving reports exist.
	reportsRoot := filepath.Join(prepared, "reports")
	if info, err := os.Stat(reportsRoot); err == nil && info.IsDir() {
		_ = filepath.WalkDir(reportsRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(prepared, p)
			if err != nil {
				return nil
			}
			if _, ok := referenced[filepath.ToSlash(rel)]; !ok {
				_ = os.Remove(p)
			}
			return nil
		})
	}
	for ref := range referenced {
		p, err := SafeRelativeFile(prepared, ref)
		if err != nil {
			return RestoreResult{}, errors.New("恢复后的报告文件关联不完整")
		}
		if info, err := os.Stat(p); err != nil || info.IsDir() {
			return RestoreResult{}, errors.New("恢复后的报告文件关联不完整")
		}
	}

	// Preserve existing encrypted backups archive directory across the swap.
	srcBackups := filepath.Join(store.Cfg.DataDir, "backups")
	if info, err := os.Stat(srcBackups); err == nil && info.IsDir() {
		if err := copyDir(srcBackups, filepath.Join(prepared, "backups")); err != nil {
			return RestoreResult{}, err
		}
	}

	// Release all SQLite file handles before Windows directory rename!
	if err := trial.Close(); err != nil {
		return RestoreResult{}, err
	}
	closedTrial = true
	if err := store.Close(); err != nil {
		return RestoreResult{}, err
	}

	if err := DirectorySwap(store, keys, prepared); err != nil {
		_ = store.Reopen(ctx)
		return RestoreResult{}, err
	}
	if err := store.Reopen(ctx); err != nil {
		return RestoreResult{}, err
	}

	return RestoreResult{
		Restored:           id,
		RestorePoint:       restorePoint.ID,
		ErasedUsersApplied: len(erased),
		ReconnectRequired:  true,
	}, nil
}

func readZipFile(zf *zip.File) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func hasForeignKeyViolations(ctx context.Context, conn *sql.DB) (bool, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	return rows.Next(), rows.Err()
}

func equalCounts(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func copyRegularFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		return copyRegularFile(p, target)
	})
}
