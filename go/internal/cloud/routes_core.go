package cloud

import (
	"database/sql"
	"encoding/json"
	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"math"
	"net/http"
	"path/filepath"
	"time"
)

func (s *Server) registerCoreRoutes() {
	// ================= 1. Health & Desktop Routes (7) =================
	s.route("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		ver, _ := db.SQLiteVersion(s.RT.Store.Pool.ReadDB)
		res := map[string]any{
			"status":      "ok",
			"edition":     "public",
			"version":     Version,
			"sqlite":      ver,
			"development": s.RT.Cfg.DevMode,
		}
		if s.RT.Cfg.DesktopMode {
			var dummy string
			initialized := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT id FROM users LIMIT 1`).Scan(&dummy) == nil
			res["edition"] = "desktop-local"
			res["desktop"] = true
			res["instance"] = s.RT.Cfg.DesktopInstance
			res["initialized"] = initialized
			res["csrf_cookie"] = s.RT.Cfg.CSRFCookieName()
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/desktop/lan", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理局域网访问", 403))
			return
		}
		writeJSON(w, http.StatusOK, s.desktopLANState(s.readDesktopLAN()))
	})

	s.route("POST /api/desktop/lan", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理局域网访问", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		enabled, _ := p["enabled"].(bool)
		var nets []string
		if enabled {
			rawNets, _ := p["networks"].([]any)
			for _, v := range rawNets {
				nets = append(nets, strVal(v))
			}
			validated, err := ValidateLANNetworks(nets)
			if err != nil {
				s.writeErr(w, err)
				return
			}
			nets = validated
		}
		if err := s.saveDesktopLAN(nets); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.desktopLANState(nets))
	})

	s.route("GET /api/desktop/ollama", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理本机 Ollama", 403))
			return
		}
		writeJSON(w, http.StatusOK, ProbeLocalOllama(r.Context(), s.RT.Store.Cfg.OllamaURL, ""))
	})

	s.route("POST /api/desktop/ollama", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理本机 Ollama", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		cleaned, err := ai.ValidateLocalOllamaAddress(strVal(p["url"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.RT.Store.cfgMu.Lock()
		s.RT.Store.Cfg.OllamaURL = cleaned
		s.RT.Cfg.OllamaURL = cleaned
		s.RT.Store.cfgMu.Unlock()
		_ = core.AtomicPrivate(filepath.Join(s.RT.Cfg.ErasuresDir, "desktop-ollama.txt"), []byte(cleaned))
		writeJSON(w, http.StatusOK, ProbeLocalOllama(r.Context(), cleaned, ""))
	})

	s.route("POST /api/desktop/local-openai", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器检查本机模型", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := ProbeLocalOpenAI(r.Context(), strVal(p["url"]), strVal(p["model"]), strVal(p["api_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/desktop/setup", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "仅允许本机初始化", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		remember := false
		if rawRem, exists := p["remember"]; exists {
			b, ok := rawRem.(bool)
			if !ok {
				s.writeErr(w, NewAuthError("INVALID_INPUT", "记住登录状态须为布尔值", 400))
				return
			}
			remember = b
		}
		err = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			var existing string
			if tx.QueryRowContext(r.Context(), `SELECT id FROM users LIMIT 1`).Scan(&existing) == nil {
				return NewAuthError("ALREADY_INITIALIZED", "本机研究空间已创建，请登录", 409)
			}
			_, err := s.RT.Auth.NewUserTx(r.Context(), tx, strVal(p["email"]), strVal(p["password"]), "admin", true)
			return err
		})
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.handleLoginResponse(w, r, strVal(p["email"]), strVal(p["password"]), remember)
	})

	// ================= 2. Auth Routes (9) =================
	s.route("GET /api/auth/csrf", func(w http.ResponseWriter, r *http.Request) {
		sess := readCookie(r, s.RT.Cfg.SessionCookieName())
		ttl := SessionTTLSeconds
		if sess != "" {
			if act, err := s.RT.Auth.ActorFromToken(r.Context(), sess); err == nil {
				var expStr string
				if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT expires_at FROM sessions WHERE token_hash=?`, act.SessionHash).Scan(&expStr) == nil {
					if expT, err := core.ParseISO8601(expStr, time.UTC); err == nil {
						rem := int(math.Ceil(time.Until(expT).Seconds()))
						if rem > 1 {
							ttl = rem
						}
					}
				}
			} else {
				sess = ""
			}
		}
		val, err := s.RT.Auth.RotateCSRF(r.Context(), sess)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.setCookie(w, s.RT.Cfg.CSRFCookieName(), val, false, ttl)
		if sess == "" {
			s.setCookie(w, s.RT.Cfg.SessionCookieName(), "", true, -1)
		}
		writeJSON(w, http.StatusOK, map[string]any{"csrf_token": val})
	})

	s.route("POST /api/auth/register", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Register(r.Context(), strVal(p["email"]), strVal(p["password"]), strVal(p["invitation"]), clientPeer(r))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		remember := false
		if rawRem, exists := p["remember"]; exists {
			b, ok := rawRem.(bool)
			if !ok {
				s.writeErr(w, NewAuthError("INVALID_INPUT", "记住登录状态须为布尔值", 400))
				return
			}
			remember = b
		}
		s.handleLoginResponse(w, r, strVal(p["email"]), strVal(p["password"]), remember)
	})

	s.route("GET /api/auth/me", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireActor(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, act.Public())
	})

	s.route("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireActor(w, r)
		if !ok {
			return
		}
		_ = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(), `UPDATE sessions SET revoked_at=? WHERE token_hash=? AND user_id=?`, core.StampUTC(time.Time{}), act.SessionHash, act.ID)
			return err
		})
		s.setCookie(w, s.RT.Cfg.SessionCookieName(), "", true, -1)
		s.setCookie(w, s.RT.Cfg.CSRFCookieName(), "", false, -1)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	})

	s.route("POST /api/auth/resend-verification", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Resend(r.Context(), strVal(p["email"]), clientPeer(r), "verify")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/request-reset", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Resend(r.Context(), strVal(p["email"]), clientPeer(r), "reset")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/verify-email", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Consume(r.Context(), strVal(p["token"]), "verify", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/reset-password", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Consume(r.Context(), strVal(p["token"]), "reset", strVal(p["password"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// ================= 3. Personal Settings & Model Profiles (13) =================
	s.route("GET /api/me/session", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"requires_login": false, "role": act.Role, "user": act.Public()})
	})

	s.route("GET /api/me/preferences", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	})

	s.route("PUT /api/me/preferences", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		body, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := SavePreferences(r.Context(), s.RT.Store, act.ID, body)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	})

	s.route("GET /api/me/settings", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		raw, _ := json.Marshal(p)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["timezone"] = "Asia/Shanghai"
		m["scheduler_enabled"] = p.MorningEnabled || p.ClosingEnabled || p.WeeklyEnabled
		writeJSON(w, http.StatusOK, map[string]any{"settings": m, "schedule": map[string]any{"plans": []any{}}, "runtime_host": "public"})
	})

	s.route("GET /api/me/config/export", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		raw, _ := json.Marshal(p)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="StockAI-preferences.json"`)
		_, _ = w.Write(raw)
	})

	s.route("GET /api/me/model-presets", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, ModelPresets)
	})

	s.route("GET /api/me/model-profiles", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := ProfileRows(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rows)
	})

	s.route("POST /api/me/model-profiles", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		raw, err := decodeBodyRaw(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		in, err := ParseAndValidateProfileInput(raw, s.RT.Cfg.DesktopMode, false)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SaveProfile(r.Context(), s.RT.Store, s.RT.Keys, act.ID, in, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PUT /api/me/model-profiles/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		raw, err := decodeBodyRaw(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		in, err := ParseAndValidateProfileInput(raw, s.RT.Cfg.DesktopMode, false)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SaveProfile(r.Context(), s.RT.Store, s.RT.Keys, act.ID, in, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/model-profiles/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		if err := RemoveProfile(r.Context(), s.RT.Store, act.ID, r.PathValue("ident")); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
	})

	s.route("POST /api/me/model-profiles/default", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var idPtr *string
		if rawID, ok := p["id"].(string); ok && rawID != "" {
			idPtr = &rawID
		}
		if err := SetDefaultProfile(r.Context(), s.RT.Store, act.ID, idPtr); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	})

	s.route("POST /api/me/model-profiles/{ident}/test", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := EnqueuePersonalJob(r.Context(), s.RT.Store, act.ID, "profile_test", true, r.PathValue("ident"), "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/model/health", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		fixed, _ := ModelSnapshot(r.Context(), s.RT.Store, act.ID, "")
		if s.RT.Cfg.DesktopMode && fixed != nil && strVal(fixed["provider"]) == "ollama" {
			st := ProbeLocalOllama(r.Context(), s.RT.Store.Cfg.OllamaURL, strVal(fixed["model"]))
			avail, _ := st["available"].(bool)
			inst, _ := st["model_installed"].(bool)
			writeJSON(w, http.StatusOK, map[string]any{
				"available": avail && inst, "configured": true, "provider": "ollama",
				"model": fixed["model"], "models": st["models"], "url": st["url"], "message": st["message"],
			})
			return
		}
		msg := "尚未选择个人默认模型；可以先生成规则报告"
		if fixed != nil {
			msg = "已选择个人默认配置；连接结果请查看模型配置中的测试任务"
		}
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "configured": fixed != nil, "message": msg})
	})
}
