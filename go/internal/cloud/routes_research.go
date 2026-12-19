package cloud

import (
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) registerResearchRoutes() {
	s.route("GET /api/me/research/options", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		watch := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT i.id,i.name,i.symbol,i.market,i.asset_class FROM instruments i JOIN user_watchlist w ON w.instrument_id=i.id WHERE w.user_id=? ORDER BY i.id`, act.ID); err == nil {
			for rows.Next() {
				var id, n, sym, mkt, ac string
				if rows.Scan(&id, &n, &sym, &mkt, &ac) == nil {
					watch = append(watch, map[string]any{"id": id, "name": n, "symbol": sym, "market": mkt, "asset_class": ac})
				}
			}
			_ = rows.Close()
		}
		reps := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,version,report_date,mode FROM personal_reports WHERE user_id=? ORDER BY generated_at DESC LIMIT 200`, act.ID); err == nil {
			for rows.Next() {
				var id, rd, m string
				var v int
				if rows.Scan(&id, &v, &rd, &m) == nil {
					reps = append(reps, map[string]any{"id": id, "version": v, "report_date": rd, "mode": m})
				}
			}
			_ = rows.Close()
		}
		profs, _ := ProfileRows(r.Context(), s.RT.Store, act.ID)
		accs := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,name FROM sim_accounts WHERE user_id=? ORDER BY created_at DESC`, act.ID); err == nil {
			for rows.Next() {
				var id, n string
				if rows.Scan(&id, &n) == nil {
					accs = append(accs, map[string]any{"id": id, "name": n})
				}
			}
			_ = rows.Close()
		}
		bts := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,created_at FROM personal_backtests WHERE user_id=? ORDER BY created_at DESC LIMIT 200`, act.ID); err == nil {
			for rows.Next() {
				var id, ca string
				if rows.Scan(&id, &ca) == nil {
					bts = append(bts, map[string]any{"id": id, "created_at": ca})
				}
			}
			_ = rows.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{"watchlist": watch, "reports": reps, "profiles": profs, "accounts": accs, "backtests": bts})
	})

	s.route("GET /api/me/readiness", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		res, err := ComputeReadiness(r.Context(), s.RT.Store, act.ID, q.Get("task"), q.Get("q"), q.Get("status"), queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/usage", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, UsageSummary(r.Context(), s.RT.Store, s.RT.Control, act.ID))
	})

	s.route("PUT /api/me/usage/limits", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, _ := parseIntAny(p["version"])
		var existingVer int
		rowExists := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT version FROM research_objects WHERE user_id=? AND kind='usage_settings'`, act.ID).Scan(&existingVer) == nil
		if !rowExists && ver != 0 {
			s.writeErr(w, NewAuthError("VERSION_CONFLICT", "用量上限版本不匹配，请刷新", 409))
			return
		}
		var verPtr *int
		if rowExists {
			verPtr = &ver
		}
		data := map[string]any{"daily": p["daily"], "monthly": p["monthly"]}
		if _, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "usage_settings", data, "usage:"+act.ID, verPtr, "active", ""); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, UsageSummary(r.Context(), s.RT.Store, s.RT.Control, act.ID))
	})

	s.route("GET /api/me/alerts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "alert", q.Get("q"), q.Get("status"), queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/alerts/preview", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data, err := ValidateAndPrepareAlert(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"condition": data, "current": SampleAlert(r.Context(), s.RT.Store, act.ID, data), "saved": false})
	})

	s.route("POST /api/me/alerts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		cKey := strVal(p["client_key"])
		if cKey == "" {
			cKey = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
		raw := mapVal(p["data"])
		if raw == nil {
			raw = map[string]any{}
		}
		reqFP := jsonFingerprint(raw)
		if prev, err := ResourceReplay(r.Context(), s.RT.Store, act.ID, "alert", cKey, reqFP); err != nil {
			s.writeErr(w, err)
			return
		} else if prev != nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		data, err := ValidateAndPrepareAlert(r.Context(), s.RT.Store, act.ID, raw)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data["creation_request_fingerprint"] = reqFP
		st := "active"
		if en, ok := data["enabled"].(bool); ok && !en {
			st = "disabled"
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "alert", data, "", nil, st, cKey)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PUT /api/me/alerts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, okV := parseIntAny(p["version"])
		if !okV || ver < 1 {
			s.writeErr(w, errors.New("更新需要当前记录的整数版本号"))
			return
		}
		data, err := ValidateAndPrepareAlert(r.Context(), s.RT.Store, act.ID, mapVal(p["data"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		st := "active"
		if en, ok := data["enabled"].(bool); ok && !en {
			st = "disabled"
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "alert", data, ident, &ver, st, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/alerts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "alert", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/alerts/events", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		page, size := queryInt(r, "page", 1), queryInt(r, "size", 20)
		if (size != 20 && size != 50) || page < 1 {
			s.writeErr(w, errors.New("分页参数无效"))
			return
		}
		var total int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM alert_events WHERE user_id=?`, act.ID).Scan(&total)
		items := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,rule_id,rule_version,event_key,triggered_at,state,facts_json FROM alert_events WHERE user_id=? ORDER BY triggered_at DESC LIMIT ? OFFSET ?`,
			act.ID, size, (page-1)*size); err == nil {
			for rows.Next() {
				var id, rid, ek, ta, st, fj string
				var rv int
				if rows.Scan(&id, &rid, &rv, &ek, &ta, &st, &fj) == nil {
					var facts any
					_ = json.Unmarshal([]byte(fj), &facts)
					items = append(items, map[string]any{"id": id, "rule_id": rid, "rule_version": rv, "event_key": ek, "triggered_at": ta, "state": st, "facts": facts})
				}
			}
			_ = rows.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "size": size, "deliveries": []any{}})
	})

	s.route("GET /api/me/alerts/settings", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.alertNotificationSettings(r.Context(), act.ID))
	})

	s.route("PUT /api/me/alerts/settings", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		en, okB := p["email_enabled"].(bool)
		if !okB {
			s.writeErr(w, errors.New("通知设置不合法"))
			return
		}
		cur := s.alertNotificationSettings(r.Context(), act.ID)
		curVer, _ := parseIntAny(cur["version"])
		reqVer, _ := parseIntAny(p["version"])
		if reqVer != curVer {
			s.writeErr(w, NewAuthError("VERSION_CONFLICT", "通知设置已改变，请刷新", 409))
			return
		}
		var verPtr *int
		if curVer > 0 {
			verPtr = &curVer
		}
		if _, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "notification_settings", map[string]any{"email_enabled": en}, "notifications:"+act.ID, verPtr, "active", ""); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.alertNotificationSettings(r.Context(), act.ID))
	})

	s.route("GET /api/me/ideas", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "idea", "", "", 1, 50)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res["items"])
	})

	s.route("POST /api/me/ideas", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if iid := strVal(p["instrument_id"]); iid != "" {
			if _, err := LoadInstrument(r.Context(), s.RT.Store, iid); err != nil {
				s.writeErr(w, err)
				return
			}
		}
		if strings.TrimSpace(strVal(p["sentence"])) == "" {
			s.writeErr(w, errors.New("请填写核心观点"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "idea", p, "", nil, "active", strVal(p["client_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/ideas/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "idea", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/journals", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		st := q.Get("status")
		if st == "" {
			st = "active"
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "journal", q.Get("q"), st, queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/journals", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		cKey := strVal(p["client_key"])
		if cKey == "" {
			cKey = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
		raw := mapVal(p["data"])
		if raw == nil || strings.TrimSpace(strVal(raw["rationale"])) == "" {
			s.writeErr(w, errors.New("请填写判断依据"))
			return
		}
		if _, err := LoadInstrument(r.Context(), s.RT.Store, strVal(raw["instrument_id"])); err != nil {
			s.writeErr(w, err)
			return
		}
		reqFP := jsonFingerprint(raw)
		if prev, err := ResourceReplay(r.Context(), s.RT.Store, act.ID, "journal", cKey, reqFP); err != nil {
			s.writeErr(w, err)
			return
		} else if prev != nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		raw["creation_request_fingerprint"] = reqFP
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "journal", raw, "", nil, "active", cKey)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/journals/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		row, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "journal", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		versions := []map[string]any{}
		if vRows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT version,created_at,payload_json FROM research_versions WHERE object_id=? AND user_id=? ORDER BY version`,
			r.PathValue("ident"), act.ID); err == nil {
			for vRows.Next() {
				var v int
				var ca, pj string
				if vRows.Scan(&v, &ca, &pj) == nil {
					var d any
					_ = json.Unmarshal([]byte(pj), &d)
					versions = append(versions, map[string]any{"version": v, "created_at": ca, "data": d})
				}
			}
			_ = vRows.Close()
		}
		row["versions"] = versions
		row["observations"] = []any{}
		writeJSON(w, http.StatusOK, row)
	})

	s.route("PUT /api/me/journals/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, okV := parseIntAny(p["version"])
		if !okV || ver < 1 {
			s.writeErr(w, errors.New("更新需要当前记录的整数版本号"))
			return
		}
		raw := mapVal(p["data"])
		if raw == nil || strings.TrimSpace(strVal(raw["rationale"])) == "" {
			s.writeErr(w, errors.New("请填写判断依据"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "journal", raw, r.PathValue("ident"), &ver, "active", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/journals/{ident}/archive", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		old, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "journal", ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, okV := parseIntAny(p["version"])
		if !okV || ver < 1 {
			s.writeErr(w, errors.New("更新需要当前记录的整数版本号"))
			return
		}
		st := "archived"
		if arch, ok := p["archived"].(bool); ok && !arch {
			st = "active"
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "journal", mapVal(old["data"]), ident, &ver, st, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/journals/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "journal", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/portfolio/{ident}/risk", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := PortfolioRisk(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/experiment-topics", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "topic", r.URL.Query().Get("q"), "", queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/experiment-topics", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		title := strings.TrimSpace(strVal(p["name"]))
		question := strings.TrimSpace(strVal(p["question"]))
		if title == "" || len([]rune(title)) > 100 || len([]rune(question)) > 2000 {
			s.writeErr(w, errors.New("课题名称或研究问题不合法"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "topic", map[string]any{"name": title, "question": question}, "", nil, "active", strVal(p["client_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/experiments", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		page, size := queryInt(r, "page", 1), queryInt(r, "size", 20)
		if (size != 20 && size != 50) || page < 1 {
			s.writeErr(w, errors.New("分页参数不合法"))
			return
		}
		topicID := r.URL.Query().Get("topic_id")
		where := "user_id=?"
		args := []any{act.ID}
		if topicID != "" {
			if _, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "topic", topicID); err != nil {
				s.writeErr(w, err)
				return
			}
			where += " AND topic_id=?"
			args = append(args, topicID)
		}
		var total int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM research_experiments WHERE "+where, args...).Scan(&total)
		qArgs := append(append([]any{}, args...), size, (page-1)*size)
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), "SELECT id FROM research_experiments WHERE "+where+" ORDER BY created_at DESC LIMIT ? OFFSET ?", qArgs...)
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
		items := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			if exp, err := OwnedExperiment(r.Context(), s.RT.Store, act.ID, id, true); err == nil {
				items = append(items, exp)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "size": size})
	})

	s.route("POST /api/me/experiments", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := EnqueueExperiment(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/experiments/compare", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		rawIDs, _ := p["ids"].([]any)
		ids := make([]string, 0, len(rawIDs))
		for _, v := range rawIDs {
			ids = append(ids, strVal(v))
		}
		res, err := CompareExperiments(r.Context(), s.RT.Store, act.ID, ids)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/experiments/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := OwnedExperiment(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), false)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/experiments/{ident}/stop", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := StopExperiment(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/help", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, AssistantKnowledge(s.RT.Store))
	})

	s.route("GET /api/me/assistant/help/{ident}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		res, err := AssistantHelpDocument(s.RT.Store, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/sessions", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "chat_session", r.URL.Query().Get("q"), "", queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/sessions", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		title := strings.TrimSpace(strVal(p["title"]))
		if title == "" {
			title = "新对话"
		}
		if len([]rune(title)) > 100 {
			s.writeErr(w, errors.New("会话名称须为1至100字"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "chat_session", map[string]any{"title": title}, "", nil, "active", strVal(p["client_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/sessions/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		row, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "chat_session", ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		page, size := queryInt(r, "page", 1), queryInt(r, "size", 20)
		if (size != 20 && size != 50) || page < 1 {
			s.writeErr(w, errors.New("分页参数无效"))
			return
		}
		var total int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM assistant_requests WHERE user_id=? AND session_id=?`, act.ID, ident).Scan(&total)
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id FROM assistant_requests WHERE user_id=? AND session_id=? ORDER BY created_at DESC LIMIT ? OFFSET ?`,
			act.ID, ident, size, (page-1)*size)
		var ids []string
		if err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			_ = rows.Close()
		}
		msgs := make([]map[string]any, 0, len(ids))
		for i := len(ids) - 1; i >= 0; i-- {
			if m, err := AssistantRequestDetail(r.Context(), s.RT.Store, act.ID, ids[i], 0); err == nil {
				msgs = append(msgs, m)
			}
		}
		row["messages"] = msgs
		row["total"] = total
		row["page"] = page
		row["size"] = size
		writeJSON(w, http.StatusOK, row)
	})

	s.route("DELETE /api/me/assistant/sessions/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "chat_session", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/sessions/{ident}/messages", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SubmitAssistantMessage(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/requests/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := AssistantRequestDetail(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), queryInt(r, "after", 0))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/requests/{ident}/stop", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := StopAssistantRequest(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/requests/{ident}/actions/{index}/apply", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		idx, err := strconv.Atoi(r.PathValue("index"))
		if err != nil {
			s.writeErr(w, errors.New("操作索引无效"))
			return
		}
		res, err := ApplyAssistantAction(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), idx)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
}
