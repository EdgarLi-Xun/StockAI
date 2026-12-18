package local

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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/google/uuid"
)

// Maintenance implements local ZIP backup creation, verification, listing, and restore
// matching backend/maintenance.py.
type Maintenance struct {
	DataDir  string
	Pool     *db.Pool
	Security *Security
	mu       sync.Mutex
}

func NewMaintenance(dataDir string, pool *db.Pool, sec *Security) *Maintenance {
	return &Maintenance{DataDir: dataDir, Pool: pool, Security: sec}
}

func inspectSQLite(path string) (map[string]int, error) {
	conn, err := db.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	var integrity string
	if err := conn.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return nil, errors.New("备份数据库完整性或关联关系校验失败")
	}
	rows, err := conn.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return nil, errors.New("备份数据库完整性或关联关系校验失败")
	}
	hasFKViolation := rows.Next()
	_ = rows.Close()
	if hasFKViolation {
		return nil, errors.New("备份数据库完整性或关联关系校验失败")
	}
	tables := []string{"instruments", "reports", "candidates", "orders", "accounts", "backtest_runs"}
	counts := make(map[string]int, len(tables))
	for _, tbl := range tables {
		var n int
		if err := conn.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tbl)).Scan(&n); err != nil {
			return nil, err
		}
		counts[tbl] = n
	}
	return counts, nil
}

func (m *Maintenance) CreateBackup(ctx context.Context) (map[string]any, error) {
	if !m.mu.TryLock() {
		return nil, errors.New("研究任务运行中，请待任务完成后备份")
	}
	defer m.mu.Unlock()
	return m.createBackupLocked(ctx)
}

func (m *Maintenance) createBackupLocked(ctx context.Context) (map[string]any, error) {
	folder := filepath.Join(m.DataDir, "backups")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	snapPath := filepath.Join(folder, ident+".sqlite3")
	defer func() { _ = os.Remove(snapPath) }()

	// VACUUM INTO creates an atomic consistent standalone SQLite snapshot even under active WAL.
	escaped := strings.ReplaceAll(filepath.ToSlash(snapPath), "'", "''")
	if err := m.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped))
		return err
	}); err != nil {
		// Fallback: VACUUM INTO cannot run inside a transaction in SQLite; execute directly on WriteDB.
		if _, err2 := m.Pool.WriteDB.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped)); err2 != nil {
			return nil, err2
		}
	}

	counts, err := inspectSQLite(snapPath)
	if err != nil {
		return nil, err
	}
	dbBytes, err := os.ReadFile(snapPath)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{"stockai.sqlite3": dbBytes}

	// Collect archived report files referenced by reports table.
	snapConn, err := db.OpenSQLite(snapPath)
	if err != nil {
		return nil, err
	}
	repRows, err := snapConn.Query(`SELECT markdown_path,html_path FROM reports`)
	if err == nil {
		reportsDir, _ := filepath.Abs(filepath.Join(m.DataDir, "reports"))
		for repRows.Next() {
			var md, ht string
			if repRows.Scan(&md, &ht) == nil {
				for _, name := range []string{md, ht} {
					p, _ := filepath.Abs(filepath.Join(reportsDir, name))
					if filepath.Dir(p) != reportsDir {
						_ = repRows.Close()
						_ = snapConn.Close()
						return nil, errors.New("报告归档缺失，备份已中止")
					}
					raw, rErr := os.ReadFile(p)
					if rErr != nil {
						_ = repRows.Close()
						_ = snapConn.Close()
						return nil, errors.New("报告归档缺失，备份已中止")
					}
					files["reports/"+name] = raw
				}
			}
		}
		_ = repRows.Close()
	}
	_ = snapConn.Close()

	hashes := make(map[string]string, len(files))
	for name, raw := range files {
		sum := sha256.Sum256(raw)
		hashes[name] = hex.EncodeToString(sum[:])
	}
	createdAt := core.TimestampSec(core.NowShanghai())
	manifest := map[string]any{
		"version":    LocalVersion,
		"created_at": createdAt,
		"counts":     counts,
		"sha256":     hashes,
	}
	manifestRaw, err := core.CompactJSON(manifest)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, raw := range files {
		w, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(raw); err != nil {
			return nil, err
		}
	}
	mw, err := zw.Create("manifest.json")
	if err != nil {
		return nil, err
	}
	if _, err := mw.Write(manifestRaw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}

	finalPath := filepath.Join(folder, ident+".zip")
	if err := core.AtomicPrivate(finalPath, buf.Bytes()); err != nil {
		return nil, err
	}
	return map[string]any{
		"id":         ident,
		"version":    LocalVersion,
		"created_at": createdAt,
		"counts":     counts,
		"sha256":     hashes,
		"size":       buf.Len(),
	}, nil
}

func (m *Maintenance) BackupPath(ident string) (string, error) {
	if len(ident) != 32 {
		return "", errors.New("备份标识不合法")
	}
	for _, r := range ident {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return "", errors.New("备份标识不合法")
		}
	}
	p := filepath.Join(m.DataDir, "backups", ident+".zip")
	if _, err := os.Stat(p); err != nil {
		return "", errors.New("备份不存在")
	}
	return p, nil
}

func (m *Maintenance) ListBackups() []map[string]any {
	folder := filepath.Join(m.DataDir, "backups")
	entries, err := os.ReadDir(folder)
	if err != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".zip") {
			continue
		}
		ident := strings.TrimSuffix(e.Name(), ".zip")
		full := filepath.Join(folder, e.Name())
		info, _ := e.Info()
		size := int64(0)
		if info != nil {
			size = info.Size()
		}
		zr, err := zip.OpenReader(full)
		if err != nil {
			out = append(out, map[string]any{"id": ident, "error": "备份清单无法读取"})
			continue
		}
		var manifest map[string]any
		for _, f := range zr.File {
			if f.Name == "manifest.json" {
				if rc, err := f.Open(); err == nil {
					raw, _ := io.ReadAll(io.LimitReader(rc, 4*1024*1024))
					_ = rc.Close()
					_ = json.Unmarshal(raw, &manifest)
				}
				break
			}
		}
		_ = zr.Close()
		if manifest == nil {
			out = append(out, map[string]any{"id": ident, "error": "备份清单无法读取"})
			continue
		}
		manifest["id"] = ident
		manifest["size"] = size
		out = append(out, manifest)
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := out[i]["created_at"].(string)
		b, _ := out[j]["created_at"].(string)
		return a > b
	})
	return out
}

func (m *Maintenance) RestoreBackup(ctx context.Context, ident, confirmation string) (map[string]any, error) {
	if confirmation != "恢复备份" {
		return nil, errors.New("请键入“恢复备份”确认替换本地数据")
	}
	if !m.mu.TryLock() {
		return nil, errors.New("任务正在运行，暂时不能恢复")
	}
	defer m.mu.Unlock()

	archivePath, err := m.BackupPath(ident)
	if err != nil {
		return nil, err
	}
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	var totalSize uint64
	zipFiles := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		totalSize += f.UncompressedSize64
		zipFiles[f.Name] = f
	}
	if totalSize > 500*1024*1024 {
		return nil, errors.New("备份超过安全解压大小")
	}
	mf, ok := zipFiles["manifest.json"]
	if !ok {
		return nil, errors.New("备份缺少清单文件")
	}
	rc, err := mf.Open()
	if err != nil {
		return nil, err
	}
	mRaw, err := io.ReadAll(io.LimitReader(rc, 4*1024*1024))
	_ = rc.Close()
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Counts map[string]int    `json:"counts"`
		SHA256 map[string]string `json:"sha256"`
	}
	if err := json.Unmarshal(mRaw, &manifest); err != nil {
		return nil, err
	}

	extracted := make(map[string][]byte, len(manifest.SHA256))
	for name, expectedHash := range manifest.SHA256 {
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.Contains(name, "\\") {
			return nil, errors.New("备份文件路径不安全")
		}
		if name != "stockai.sqlite3" {
			parts := strings.Split(name, "/")
			ext := strings.ToLower(filepath.Ext(name))
			if len(parts) != 2 || parts[0] != "reports" || (ext != ".md" && ext != ".html") {
				return nil, errors.New("备份文件路径不安全")
			}
		}
		zf, ok := zipFiles[name]
		if !ok {
			return nil, errors.New("备份缺少清单中的文件")
		}
		frc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(frc)
		_ = frc.Close()
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != expectedHash {
			return nil, errors.New("备份校验和不匹配")
		}
		extracted[name] = raw
	}

	candPath := filepath.Join(m.DataDir, "restore-"+strings.ReplaceAll(uuid.NewString(), "-", "")+".sqlite3")
	if err := core.AtomicPrivate(candPath, extracted["stockai.sqlite3"]); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(candPath) }()

	counts, err := inspectSQLite(candPath)
	if err != nil {
		return nil, err
	}
	for k, v := range manifest.Counts {
		if counts[k] != v {
			return nil, errors.New("备份记录数量不匹配")
		}
	}

	safety, err := m.createBackupLocked(ctx)
	if err != nil {
		return nil, err
	}

	reportsDir := filepath.Join(m.DataDir, "reports")
	if err := os.MkdirAll(reportsDir, 0o700); err != nil {
		return nil, err
	}
	for name, raw := range extracted {
		if strings.HasPrefix(name, "reports/") {
			target := filepath.Join(reportsDir, filepath.Base(name))
			if err := core.AtomicPrivate(target, raw); err != nil {
				return nil, err
			}
		}
	}

	// Replace active DB safely via Pool.ReplaceFromFile (holds writeMu without copying locks).
	if err := m.Pool.ReplaceFromFile(extracted["stockai.sqlite3"], core.AtomicPrivate); err != nil {
		return nil, err
	}
	_, _ = m.Pool.WriteDB.ExecContext(ctx, `INSERT INTO notifications(ts,level,message) VALUES(?,?,?)`,
		core.TimestampSec(core.NowShanghai()), "info", "备份恢复完成，数量与关联校验通过；已保留恢复前的安全备份。")
	if m.Security != nil {
		m.Security.ClearTokens()
	}
	return map[string]any{"restored": true, "counts": counts, "safety_backup": safety["id"]}, nil
}
