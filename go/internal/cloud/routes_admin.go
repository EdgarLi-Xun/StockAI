package cloud

import (
	"database/sql"
	"errors"
	"fmt"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"net/http"
	"os"
	"strings"
	"time"
)

func (s *Server) registerAdminRoutes() {
	// ================= 6. Admin Core Routes (20) =================
	s.route("GET /api/admin/users", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,email,role,status,verified_at,created_at FROM users ORDER BY created_at`)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, email, role, st, ca string
			var va sql.NullString
			if rows.Scan(&id, &email, &role, &st, &va, &ca) == nil {
				out = append(out, map[string]any{"id": id, "email": email, "role": role, "status": st, "verified_at": nullableStr(va), "created_at": ca})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("GET /api/admin/mail", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, ViewSMTPSettings(r.Context(), s.RT.Store))
	})

	s.route("PUT /api/admin/mail", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SaveSMTPSettings(r.Context(), s.RT.Store, s.RT.Keys, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/admin/status", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ver, _ := db.SQLiteVersion(s.RT.Store.Pool.ReadDB)
		var pending, failed int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mail_outbox WHERE state IN('queued','retry','sending')`).Scan(&pending)
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mail_outbox WHERE state='failed'`).Scan(&failed)
		writeJSON(w, http.StatusOK, map[string]any{
			"smtp_configured":   SMTPConfigured(r.Context(), s.RT.Store),
			"backup_configured": strings.HasPrefix(s.RT.Cfg.AgeRecipient, "age1"),
			"ollama_enabled":    s.RT.Cfg.OllamaEnabled,
			"sqlite":            ver,
			"mail_pending":      pending,
			"mail_failed":       failed,
		})
	})

	s.route("POST /api/admin/users/{ident}/status", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		disabled := true
		if b, ok := p["disabled"].(bool); ok {
			disabled = b
		}
		if err := s.RT.Auth.SetUserDisabled(r.Context(), act, r.PathValue("ident"), disabled); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	})

	s.route("GET /api/admin/invitations", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,created_at,expires_at,revoked_at,used_at FROM invitations ORDER BY created_at DESC LIMIT 100`)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, ca, ea string
			var ra, ua sql.NullString
			if rows.Scan(&id, &ca, &ea, &ra, &ua) == nil {
				out = append(out, map[string]any{"id": id, "created_at": ca, "expires_at": ea, "revoked_at": nullableStr(ra), "used_at": nullableStr(ua)})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/admin/invitations", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Auth.CreateInvitation(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/admin/invitations/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		_ = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(), `UPDATE invitations SET revoked_at=? WHERE id=? AND used_at IS NULL`, core.StampUTC(time.Time{}), ident)
			return err
		})
		_ = s.RT.Store.Audit(r.Context(), act.ID, "revoke_invitation", ident)
		writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
	})

	s.route("GET /api/admin/market", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id FROM instruments ORDER BY market,symbol`)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		out := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			if item, err := LoadInstrument(r.Context(), s.RT.Store, id); err == nil {
				out = append(out, item)
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/admin/instruments/{ident}/verify", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ident := r.PathValue("ident")
		res, err := VerifyInstrument(r.Context(), s.RT.Store, ident, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		_ = s.RT.Store.Audit(r.Context(), act.ID, "verify_instrument", ident)
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/instruments/{ident}/sync", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, err := LoadInstrument(r.Context(), s.RT.Store, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, _ := decodeBodyMap(r)
		tf := strVal(p["timeframe"])
		if tf == "" {
			tf = "1d"
		}
		if tf != "1d" && tf != "15m" && tf != "60m" {
			s.writeErr(w, errors.New("无效周期"))
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "instrument", ident, tf)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/instruments/{ident}/announcements", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, err := LoadInstrument(r.Context(), s.RT.Store, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "announcements", ident, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/instruments/{ident}/bars/import", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := ImportBars(r.Context(), s.RT.Store, r.PathValue("ident"), p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/admin/jobs", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, ListSiteJobs(r.Context(), s.RT.Store))
	})

	s.route("POST /api/admin/jobs", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		kind := strVal(p["kind"])
		if kind == "" {
			kind = "sync"
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, kind, "", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/jobs/{ident}/retry", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		res, err := RetrySiteJob(r.Context(), s.RT.Store, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/admin/backups", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		res, err := ListBackups(s.RT.Store, s.RT.Journal)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/backups", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "backup", "", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		_ = s.RT.Store.Audit(r.Context(), act.ID, "backup_create", strVal(res["id"]))
		writeJSON(w, http.StatusOK, map[string]any{"id": res["id"], "status": "queued"})
	})

	s.route("POST /api/admin/backups/{ident}/reauth", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, _, err := RegisteredBackup(s.RT.Store, s.RT.Journal, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		grant, err := s.RT.Auth.Reauth(r.Context(), act, strVal(p["password"]), ident, "backup_export")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"grant": grant})
	})

	s.route("POST /api/admin/backups/{ident}/download", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		if err := s.RT.Auth.ConsumeGrant(r.Context(), act, r.Header.Get("X-Reauth-Grant"), ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, _, err := RegisteredBackup(s.RT.Store, s.RT.Journal, ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data, err := os.ReadFile(p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		_ = s.RT.Store.Audit(r.Context(), act.ID, "backup_export", ident)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="StockAI-%s.age"`, ident))
		_, _ = w.Write(data)
	})
}
