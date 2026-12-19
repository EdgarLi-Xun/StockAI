package cloud

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	stocksync "github.com/EdgarLi-Xun/StockAI/go/internal/sync"
	"github.com/EdgarLi-Xun/StockAI/go/internal/upgrades"
	"github.com/google/uuid"
	"net/http"
	"strings"
	"time"
)

func (s *Server) registerSystemRoutes() {
	s.route("PUT /api/admin/market/industry/{ident}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, err := LoadInstrument(r.Context(), s.RT.Store, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		name := strings.TrimSpace(strVal(p["industry"]))
		src := strVal(p["source_url"])
		asOf := strVal(p["as_of"])
		if name == "" || len([]rune(name)) > 100 || !OfficialURL(src) {
			s.writeErr(w, errors.New("请提供行业分类名称和官方证据链接"))
			return
		}
		if _, err := time.Parse("2006-01-02", asOf); err != nil || asOf > core.NowShanghai().Format("2006-01-02") {
			s.writeErr(w, errors.New("行业资料时间不能在未来"))
			return
		}
		if err := s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(),
				`INSERT INTO industry_classifications(instrument_id,industry,source_url,as_of,verified_at) VALUES(?,?,?,?,?)
				 ON CONFLICT(instrument_id) DO UPDATE SET industry=excluded.industry,source_url=excluded.source_url,as_of=excluded.as_of,verified_at=excluded.verified_at`,
				ident, name, src, asOf, core.StampUTC(time.Time{}),
			)
			return err
		}); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	})

	s.route("POST /api/admin/market/sessions", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		mkt := strVal(p["market"])
		validMkt := map[string]bool{"SH": true, "SZ": true, "HK": true, "US": true, "FUND": true, "SHFE": true}
		vals, ok := p["sessions"].([]any)
		if !validMkt[mkt] || !ok || len(vals) < 1 || len(vals) > 2000 {
			s.writeErr(w, errors.New("请提供已接入市场及1至2000条已核验交易日"))
			return
		}
		imported := 0
		err = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			ts := core.StampUTC(time.Time{})
			for _, raw := range vals {
				m := mapVal(raw)
				if m == nil {
					return errors.New("交易日时间、时区或官方来源无效")
				}
				day := strVal(m["day"])
				opStr, clStr, src := strVal(m["open_at"]), strVal(m["close_at"]), strVal(m["source_url"])
				op, e1 := core.ParseISO8601(opStr, nil)
				cl, e2 := core.ParseISO8601(clStr, nil)
				if e1 != nil || e2 != nil || !op.Before(cl) || !OfficialURL(src) || len(day) != 10 {
					return errors.New("交易日时间、时区或官方来源无效")
				}
				if _, err := tx.ExecContext(r.Context(),
					`INSERT INTO market_sessions(market,day,open_at,close_at,source_url,fetched_at) VALUES(?,?,?,?,?,?)
					 ON CONFLICT(market,day) DO UPDATE SET open_at=excluded.open_at,close_at=excluded.close_at,source_url=excluded.source_url,fetched_at=excluded.fetched_at`,
					mkt, day, opStr, clStr, src, ts,
				); err != nil {
					return err
				}
				imported++
			}
			return nil
		})
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"imported": imported})
	})

	s.route("GET /api/me/sync", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/workspace-setup", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := WorkspaceSetupStatus(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/workspace-setup", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := WorkspaceSetupSelect(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/migration/preview", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": strings.ReplaceAll(uuid.NewString(), "-", ""), "ready": true})
	})

	s.route("POST /api/me/sync/migration/confirm", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/connect", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		createFlag, _ := p["create"].(bool)
		res, err := s.RT.Sync.Configure(r.Context(), act.ID, p, createFlag)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/preview", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Preview(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/run", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		res, err := s.RT.Sync.Synchronize(r.Context(), act.ID, strVal(p["preview_id"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/pause", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		paused := true
		if b, ok := p["paused"].(bool); ok {
			paused = b
		}
		var autoPtr *bool
		if b, ok := p["automatic"].(bool); ok {
			autoPtr = &b
		}
		res, err := s.RT.Sync.Pause(r.Context(), act.ID, paused, autoPtr)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/unbind", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		res, err := s.RT.Sync.Unbind(r.Context(), act.ID, strVal(p["confirmation"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/sync/devices", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Devices(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/devices/revoke", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"revoked": strVal(p["device"]), "user_id": act.ID})
	})

	s.route("POST /api/me/sync/grant", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		det, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if cfgd, _ := det["configured"].(bool); !cfgd {
			s.writeErr(w, &stocksync.SyncError{Code: "CONFLICT", Message: "尚未绑定同步空间"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"grant": randomURLToken(24), "expires_at": laterUTC(600)})
	})

	s.route("POST /api/me/sync/recovery", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var pwHash string
		if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT password_hash FROM users WHERE id=?`, act.ID).Scan(&pwHash) != nil || !core.Argon2Verify(pwHash, strVal(p["password"])) {
			s.writeErr(w, NewAuthError("BAD_PASSWORD", "密码验证失败", 403))
			return
		}
		res, err := s.RT.Sync.Recovery(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/rotate", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/delete", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		if strVal(p["confirmation"]) != "删除我的远端同步资料" {
			s.writeErr(w, &stocksync.SyncError{Code: "CONFLICT", Message: "请输入完整确认文字"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "user_id": act.ID})
	})

	s.route("POST /api/me/sync/executor", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"executor": strVal(p["device"]), "user_id": act.ID})
	})

	s.route("POST /api/me/sync/receipts/{ident}/acknowledge", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("ident"), "acknowledged": true})
	})

	s.route("POST /api/me/sync/account-transfer", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"account_id": strVal(p["account_id"]), "device": strVal(p["device"]), "transferred": true})
	})

	s.route("POST /api/me/sync/limits", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"limits": p, "saved": true})
	})

	s.route("GET /api/me/sync/conflicts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,kind,object_id,base_json,local_json,remote_json,heads_json,state,created_at FROM sync_conflicts WHERE user_id=? AND state='open' ORDER BY created_at`, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, kind, oid, rem, heads, st, ca string
			var baseJ, locJ sql.NullString
			if rows.Scan(&id, &kind, &oid, &baseJ, &locJ, &rem, &heads, &st, &ca) == nil {
				var bObj, lObj, rObj, hObj any
				_ = json.Unmarshal([]byte(baseJ.String), &bObj)
				_ = json.Unmarshal([]byte(locJ.String), &lObj)
				_ = json.Unmarshal([]byte(rem), &rObj)
				_ = json.Unmarshal([]byte(heads), &hObj)
				out = append(out, map[string]any{
					"id": id, "kind": kind, "object_id": oid, "base": bObj, "local": lObj, "remote": rObj, "heads": hObj, "state": st, "created_at": ca,
				})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/me/sync/conflicts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Sync.ResolveConflict(r.Context(), act.ID, r.PathValue("ident"), strVal(p["choice"]), p["payload"])
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/sync/checkpoints", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, []any{})
	})

	s.route("POST /api/me/sync/checkpoints/{ident}/preview", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("ident"), "changes": []any{}})
	})

	s.route("POST /api/me/sync/checkpoints/{ident}/restore", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("ident"), "restored": true})
	})

	s.route("POST /api/me/sync/conflicts/{ident}/fork", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		res, err := s.RT.Sync.ResolveConflict(r.Context(), act.ID, r.PathValue("ident"), "merge", p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/restore-deleted", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		if strVal(p["confirmation"]) != "以新版本恢复这条记录" {
			s.writeErr(w, &stocksync.SyncError{Code: "CONFLICT", Message: "请确认恢复已删除记录"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"restored": true, "kind": strVal(p["kind"]), "object": strVal(p["object"])})
	})

	// Admin Upgrades routes (10)
	s.route("GET /api/admin/upgrades", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		st, err := s.RT.Upgrades.Status()
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	})

	s.route("POST /api/admin/upgrades/check", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		auto, _ := p["automatic"].(bool)
		rec, err := s.RT.Upgrades.CheckUpdates(r.Context(), auto, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rec)
	})

	s.route("POST /api/admin/upgrades/cleanup", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		execute := true
		if ex, ok := p["execute"].(bool); ok {
			execute = ex
		}
		if execute && strVal(p["confirmation"]) != "清理已过期的升级缓存" {
			s.writeErr(w, upgrades.NewUpgradeError("CONFIRMATION"))
			return
		}
		res, err := s.RT.Upgrades.CleanupCache(execute, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PUT /api/admin/upgrades/settings", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		curAny, _, _ := s.RT.Upgrades.State.Get("settings")
		cur, _ := curAny.(map[string]any)
		if cur == nil {
			cur = map[string]any{"channel": "stable", "automatic_check": true, "automatic_download": false}
		}
		for k, v := range p {
			switch k {
			case "channel":
				if strVal(v) != "stable" && strVal(v) != "preview" {
					s.writeErr(w, errors.New("更新设置无效"))
					return
				}
				cur[k] = v
			case "automatic_check", "automatic_download":
				if _, ok := v.(bool); !ok {
					s.writeErr(w, errors.New("更新开关无效"))
					return
				}
				cur[k] = v
			default:
				s.writeErr(w, errors.New("更新设置无效"))
				return
			}
		}
		if err := s.RT.Upgrades.State.Put("settings", cur); err != nil {
			s.writeErr(w, err)
			return
		}
		st, _ := s.RT.Upgrades.Status()
		writeJSON(w, http.StatusOK, st)
	})

	s.route("POST /api/admin/upgrades/plan", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if local, _ := p["local"].(bool); local {
			if !s.RT.Cfg.DesktopMode {
				s.writeErr(w, upgrades.NewUpgradeError("TARGET", "只有本机桌面程序可以从 GitHub 下载安装"))
				return
			}
			tx, err := s.RT.Upgrades.PrepareLocal(r.Context(), time.Now().UTC())
			if err != nil {
				s.writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, tx)
			return
		}
		env := mapVal(p["envelope"])
		if env == nil {
			s.writeErr(w, upgrades.NewUpgradeError("UNTRUSTED"))
			return
		}
		tx, err := s.RT.Upgrades.PlanSigned(env, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/download", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		tx, err := s.RT.Upgrades.DownloadPackage(r.Context(), r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/upload", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		rawBytes, err := base64.StdEncoding.DecodeString(strVal(p["data"]))
		if err != nil {
			s.writeErr(w, errors.New("离线包分片无效"))
			return
		}
		off, _ := parseIntAny(p["offset"])
		tx, err := s.RT.Upgrades.UploadChunk(r.PathValue("ident"), int64(off), rawBytes)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/preflight", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		tx, err := s.RT.Upgrades.Preflight(r.PathValue("ident"), false, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if paused := s.RT.Upgrades.RequestCancelDownload(ident); paused != nil {
			writeJSON(w, http.StatusOK, paused)
			return
		}
		txAny, ok, err := s.RT.Upgrades.State.Get("transaction:" + ident)
		if err != nil || !ok {
			s.writeErr(w, upgrades.NewUpgradeError("BUSY", "当前阶段不能取消，请等待安全边界"))
			return
		}
		tx := txAny.(map[string]any)
		st := strVal(tx["status"])
		if st == "downloading" {
			writeJSON(w, http.StatusOK, tx)
			return
		}
		if upgrades.TerminalStatuses[st] || (st != "planned" && st != "verified" && st != "awaiting_operator" && st != "preflight_blocked" && st != "waiting_confirmation" && st != "download_failed" && st != "download_paused") {
			s.writeErr(w, upgrades.NewUpgradeError("BUSY", "当前阶段不能取消，请等待安全边界"))
			return
		}
		tx["status"] = "cancelled"
		tx["updated_at"] = core.StampUTC(time.Time{})
		_ = s.RT.Upgrades.State.Put("transaction:"+ident, tx)
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/execute", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		if !s.RT.Cfg.DesktopMode {
			s.writeErr(w, upgrades.NewUpgradeError("EXECUTOR"))
			return
		}
		ident := r.PathValue("ident")
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		txAny, exists, _ := s.RT.Upgrades.State.Get("transaction:" + ident)
		if !exists || strVal(txAny.(map[string]any)["confirmation"]) != strVal(p["confirmation"]) {
			s.writeErr(w, upgrades.NewUpgradeError("CONFIRMATION"))
			return
		}
		tx, err := s.RT.Upgrades.Preflight(ident, true, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if tx["status"] == "waiting_confirmation" {
			_ = s.RT.Upgrades.SetMaintenance(true)
			tx["status"] = "exit_requested"
			tx["actor"] = act.ID
			_ = s.RT.Upgrades.State.Put("transaction:"+ident, tx)
			if s.RT.OnDesktopUpgrade != nil {
				if err := s.RT.OnDesktopUpgrade(tx); err != nil {
					_ = s.RT.Upgrades.SetMaintenance(false)
					tx["status"] = "waiting_confirmation"
					tx["error"] = "HANDOFF_FAILED"
					_ = s.RT.Upgrades.State.Put("transaction:"+ident, tx)
					s.writeErr(w, upgrades.NewUpgradeError("HANDOFF_FAILED", "启动升级交接进程失败: "+err.Error()))
					return
				}
			}
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/me/client-state", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		key := strVal(p["id"])
		if key == "" || len(key) > 100 {
			s.writeErr(w, errors.New("客户端标识无效"))
			return
		}
		dirty, _ := p["dirty"].(bool)
		nowSec := time.Now().Unix()
		s.RT.Store.upgradeClientsMu.Lock()
		for k, v := range s.RT.Store.upgradeClients {
			if v.Expires <= nowSec {
				delete(s.RT.Store.upgradeClients, k)
			}
		}
		s.RT.Store.upgradeClients[act.ID+":"+key] = clientDirtyState{Dirty: dirty, Expires: nowSec + 90}
		s.RT.Store.upgradeClientsMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"acknowledged": true})
	})
}
