package cloud

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"github.com/google/uuid"
)

const ResearchRuleVersion = "research-workbench/1"

var validResourceKinds = map[string]bool{
	"alert":                 true,
	"journal":               true,
	"topic":                 true,
	"chat_session":          true,
	"usage_settings":        true,
	"notification_settings": true,
	"readiness":             true,
	"idea":                  true,
	"context_snapshot":      true,
}

func jsonFingerprint(v any) string {
	b, err := core.CanonicalJSON(v)
	if err != nil {
		b, _ = json.Marshal(v)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ResourceGet fetches an owned research_objects row.
func ResourceGet(ctx context.Context, store *Store, uid, kind, ident string) (map[string]any, error) {
	if !validResourceKinds[kind] {
		return nil, errors.New("资源类型无效")
	}
	var id, userID, k, status, createdAt, updatedAt, payloadJSON string
	var ver int
	var cKey sql.NullString
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,user_id,kind,version,status,created_at,updated_at,payload_json,client_key
		 FROM research_objects WHERE id=? AND user_id=? AND kind=?`, ident, uid, kind,
	).Scan(&id, &userID, &k, &ver, &status, &createdAt, &updatedAt, &payloadJSON, &cKey)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "记录不存在", 404)
	}
	var data map[string]any
	_ = json.Unmarshal([]byte(payloadJSON), &data)
	return map[string]any{
		"id": id, "user_id": userID, "kind": k, "version": ver, "status": status,
		"created_at": createdAt, "updated_at": updatedAt, "client_key": nullableStr(cKey), "data": data,
	}, nil
}

// ResourceList returns paginated owned research_objects filtered by status and q.
func ResourceList(ctx context.Context, store *Store, uid, kind, q, status string, page, size int) (map[string]any, error) {
	if !validResourceKinds[kind] || (size != 20 && size != 50) || page < 1 {
		return nil, errors.New("分页或资源类型无效")
	}
	where := "user_id=? AND kind=?"
	args := []any{uid, kind}
	if status != "" {
		where += " AND status=?"
		args = append(args, status)
	}
	if q != "" {
		if len(q) > 100 {
			q = q[:100]
		}
		where += " AND payload_json LIKE ?"
		args = append(args, "%"+q+"%")
	}
	var total int
	if err := store.Pool.ReadDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM research_objects WHERE "+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	qArgs := append(append([]any{}, args...), size, (page-1)*size)
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		"SELECT id,user_id,kind,version,status,created_at,updated_at,payload_json,client_key FROM research_objects WHERE "+where+" ORDER BY updated_at DESC,id LIMIT ? OFFSET ?",
		qArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []map[string]any{}
	for rows.Next() {
		var id, userID, k, st, ca, ua, pj string
		var ver int
		var ck sql.NullString
		if err := rows.Scan(&id, &userID, &k, &ver, &st, &ca, &ua, &pj, &ck); err != nil {
			return nil, err
		}
		var data map[string]any
		_ = json.Unmarshal([]byte(pj), &data)
		items = append(items, map[string]any{
			"id": id, "user_id": userID, "kind": k, "version": ver, "status": st,
			"created_at": ca, "updated_at": ua, "client_key": nullableStr(ck), "data": data,
		})
	}
	return map[string]any{"items": items, "total": total, "page": page, "size": size}, rows.Err()
}

// ResourceReplay checks idempotent client_key creation against requestFingerprint.
func ResourceReplay(ctx context.Context, store *Store, uid, kind, clientKey, reqFP string) (map[string]any, error) {
	if clientKey == "" {
		return nil, nil
	}
	var id, payloadJSON string
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,payload_json FROM research_objects WHERE user_id=? AND kind=? AND client_key=?`,
		uid, kind, clientKey,
	).Scan(&id, &payloadJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, ok := store.ActiveUser(ctx, store.Pool.ReadDB, uid); !ok {
		return nil, NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
	}
	var data map[string]any
	_ = json.Unmarshal([]byte(payloadJSON), &data)
	if strVal(data["creation_request_fingerprint"]) != reqFP {
		return nil, NewAuthError("REQUEST_CONFLICT", "同一请求标识不能用于不同内容；旧请求缺少原始指纹时请使用新标识", 409)
	}
	return ResourceGet(ctx, store, uid, kind, id)
}

// ResourceSave creates or version-updates an owned research object and appends research_versions.
func ResourceSave(ctx context.Context, store *Store, uid, kind string, data map[string]any, ident string, version *int, status, clientKey string) (map[string]any, error) {
	if !validResourceKinds[kind] {
		return nil, errors.New("资源类型无效")
	}
	if ident == "" {
		ident = strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	if status == "" {
		status = "active"
	}
	ts := core.StampUTC(time.Time{})

	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()

	var replayID string
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
		}
		var existingVer int
		var existingCreated, existingPayload string
		rowErr := tx.QueryRowContext(ctx,
			`SELECT version,created_at,payload_json FROM research_objects WHERE id=? AND user_id=? AND kind=?`,
			ident, uid, kind,
		).Scan(&existingVer, &existingCreated, &existingPayload)
		hasRow := rowErr == nil

		if version != nil {
			if !hasRow {
				return NewAuthError("NOT_FOUND", "记录不存在", 404)
			}
			if *version != existingVer {
				return NewAuthError("VERSION_CONFLICT", "其他页面已保存新版本，请重新加载后编辑", 409)
			}
		} else if hasRow {
			return NewAuthError("VERSION_CONFLICT", "请携带当前版本号更新", 409)
		}

		if hasRow {
			var prev map[string]any
			if json.Unmarshal([]byte(existingPayload), &prev) == nil {
				if fp := strVal(prev["creation_request_fingerprint"]); fp != "" {
					data["creation_request_fingerprint"] = fp
				}
			}
		} else if clientKey != "" {
			var oldID, oldPayload string
			if err := tx.QueryRowContext(ctx,
				`SELECT id,payload_json FROM research_objects WHERE user_id=? AND kind=? AND client_key=?`,
				uid, kind, clientKey,
			).Scan(&oldID, &oldPayload); err == nil {
				var prev map[string]any
				_ = json.Unmarshal([]byte(oldPayload), &prev)
				origFP := strVal(data["creation_request_fingerprint"])
				same := false
				if origFP != "" {
					same = strVal(prev["creation_request_fingerprint"]) == origFP
				} else {
					same = jsonFingerprint(prev) == jsonFingerprint(data)
				}
				if !same {
					return NewAuthError("REQUEST_CONFLICT", "相同请求标识不能用于不同内容", 409)
				}
				replayID = oldID
				return nil
			}
		}

		newVer := 1
		createdAt := ts
		if hasRow {
			newVer = existingVer + 1
			createdAt = existingCreated
		}
		payloadBytes, err := core.CanonicalJSON(data)
		if err != nil {
			return err
		}
		var ckVal any
		if clientKey != "" {
			ckVal = clientKey
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO research_objects(id,user_id,kind,version,status,created_at,updated_at,payload_json,client_key)
			 VALUES(?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(id) DO UPDATE SET version=excluded.version,status=excluded.status,updated_at=excluded.updated_at,payload_json=excluded.payload_json`,
			ident, uid, kind, newVer, status, createdAt, ts, string(payloadBytes), ckVal,
		); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO research_versions(object_id,user_id,version,created_at,payload_json) VALUES(?,?,?,?,?)`,
			ident, uid, newVer, ts, string(payloadBytes),
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	if replayID != "" {
		return ResourceGet(ctx, store, uid, kind, replayID)
	}
	return ResourceGet(ctx, store, uid, kind, ident)
}

// ResourceDelete records an authoritative deletion in ResearchControl and deletes the object + related pending jobs.
func ResourceDelete(ctx context.Context, store *Store, ctrl *ResearchControl, uid, kind, ident string) (map[string]any, error) {
	if _, err := ResourceGet(ctx, store, uid, kind, ident); err != nil {
		return nil, err
	}
	store.PublishMu.Lock()
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	var stoppedJobs []string
	err := func() error {
		defer ul.Unlock()
		defer store.PublishMu.Unlock()
		if kind == "topic" {
			var expID string
			if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT id FROM research_experiments WHERE user_id=? AND topic_id=? LIMIT 1`, uid, ident).Scan(&expID); err == nil {
				return NewAuthError("TOPIC_HAS_EXPERIMENTS", "课题包含独立实验，请归档课题以保留实验历史", 409)
			}
		}
		if ctrl != nil {
			if err := ctrl.Delete(uid, kind, ident); err != nil {
				return err
			}
		}
		return store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			ts := core.StampUTC(time.Time{})
			if kind == "chat_session" {
				rows, err := tx.QueryContext(ctx, `SELECT job_id FROM assistant_requests WHERE user_id=? AND session_id=? AND job_id IS NOT NULL`, uid, ident)
				if err == nil {
					for rows.Next() {
						var jid string
						if rows.Scan(&jid) == nil && jid != "" {
							stoppedJobs = append(stoppedJobs, jid)
						}
					}
					_ = rows.Close()
				}
				for _, jid := range stoppedJobs {
					_, _ = tx.ExecContext(ctx, `UPDATE personal_jobs SET status='cancelled',error_code='SOURCE_DELETED',finished_at=?,snapshot_json='{}' WHERE id=? AND user_id=?`, ts, jid, uid)
				}
			}
			if kind == "alert" {
				_, _ = tx.ExecContext(ctx, `UPDATE alert_events SET state='cancelled' WHERE user_id=? AND rule_id=? AND state IN('pending','pending_dnd')`, uid, ident)
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM research_objects WHERE id=? AND user_id=? AND kind=?`, ident, uid, kind)
			return err
		})
	}()
	if err != nil {
		return nil, err
	}
	for _, jid := range stoppedJobs {
		store.CancelJob(jid)
	}
	return map[string]any{"deleted": true, "id": ident}, nil
}

// ComputeReadiness calculates paginated evidence/data readiness issues for uid's watchlist.
func ComputeReadiness(ctx context.Context, store *Store, uid, task, q, status string, page, size int) (map[string]any, error) {
	if (size != 20 && size != 50) || page < 1 {
		return nil, errors.New("分页参数不合法")
	}
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	nowAt := core.NowShanghai()
	cal := MarketCalendar(ctx, store, nowAt)
	watchRows, err := WatchRows(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	issues := []map[string]any{}
	objects := []map[string]any{}
	budgetDec, _ := engine.DecFloat(prefs.Budget)

	for _, item := range watchRows {
		start := len(issues)
		iid := strVal(item["id"])
		name := strVal(item["name"])
		mkt := strVal(item["market"])
		ac := strVal(item["asset_class"])
		last := mapVal(item["quote"])
		addIssue := func(code, msg, scope, sev string, adminReq bool) {
			srcURL := strVal(item["source_url"])
			var qTime, cAt any
			if last != nil {
				if s := strVal(last["source_url"]); s != "" {
					srcURL = s
				}
				qTime = last["ts"]
				cAt = last["fetched_at"]
			}
			issues = append(issues, map[string]any{
				"instrument_id": iid, "name": name, "code": code, "message": msg, "task": scope, "status": sev,
				"source_url": srcURL, "quote_time": qTime, "collected_at": cAt, "verified_at": item["verified_at"],
				"rule_version": ResearchRuleVersion,
				"action":       map[string]any{"page": "watchlist", "instrument_id": iid, "admin_required": adminReq},
			})
		}

		if (mkt == "SH" || mkt == "SZ") && (ac == "stock" || ac == "etf") {
			for _, msg := range RiskReasons(item, prefs, nowAt) {
				addIssue("RISK_"+jsonFingerprint(msg)[:10], msg, "candidate", "blocked", true)
			}
			for _, msg := range FreshReasons(last, cal) {
				sev := "blocked"
				if last == nil {
					sev = "unknown"
				}
				addIssue("QUOTE_"+jsonFingerprint(msg)[:10], msg, "candidate", sev, true)
			}
			if last != nil {
				if priceDec, err := engine.DecFloat(floatVal(last["close"])); err == nil {
					if b, err := engine.BudgetCheck(priceDec, ParseEngineRules(item), ac, prefs.Fees, budgetDec, nil); err == nil && !b.WithinBudget {
						addIssue("BUDGET_EXCEEDED", "最低合法数量含费超过个人预算", "candidate", "blocked", false)
					}
				}
			}
			var barCount int
			_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM bars WHERE instrument_id=? AND timeframe='1d'`, iid).Scan(&barCount)
			if barCount < 40 {
				addIssue("HISTORY_SHORT", "历史长度不足以进行可靠的严格回测", "strict_backtest", "blocked", true)
			}
		} else {
			addIssue("OBSERVATION_ONLY", "此类资料用于行情观察，不适用境内普通买入候选", "candidate", "not_applicable", false)
			addIssue("BACKTEST_NOT_APPLICABLE", "此类资料不适用当前境内股票与ETF撮合回测", "strict_backtest", "not_applicable", false)
			if last == nil && item["observation"] == nil {
				addIssue("OBSERVATION_QUOTE_UNKNOWN", "尚无有效观察报价", "market", "unknown", true)
			}
		}

		own := issues[start:]
		state := "ready"
		for _, r := range own {
			if r["status"] == "blocked" {
				state = "blocked"
				break
			}
			if r["status"] == "unknown" {
				state = "unknown"
			}
		}
		abilities := map[string]string{}
		for _, ab := range []string{"candidate", "strict_backtest", "market"} {
			abState := "ready"
			for _, sev := range []string{"blocked", "unknown", "hint", "not_applicable"} {
				found := false
				for _, r := range own {
					if r["task"] == ab && r["status"] == sev {
						found = true
						break
					}
				}
				if found {
					abState = sev
					break
				}
			}
			abilities[ab] = abState
		}
		objects = append(objects, map[string]any{
			"instrument_id": iid, "name": name, "status": state, "abilities": abilities, "issues": len(own),
		})
	}

	reasonCounts := map[string]int{}
	affected := map[string]bool{}
	for _, r := range issues {
		c := strVal(r["code"])
		reasonCounts[c]++
		if r["status"] != "not_applicable" {
			affected[strVal(r["instrument_id"])] = true
		}
	}
	overall := "ready"
	if len(objects) == 0 {
		overall = "empty"
	} else {
		for _, o := range objects {
			if o["status"] == "blocked" {
				overall = "blocked"
				break
			}
			if o["status"] == "unknown" {
				overall = "unknown"
			}
		}
	}

	qFold := strings.ToLower(strings.TrimSpace(q))
	filtered := []map[string]any{}
	for _, r := range issues {
		if task != "" && r["task"] != task {
			continue
		}
		if status != "" && r["status"] != status {
			continue
		}
		if qFold != "" && !strings.Contains(strings.ToLower(strVal(r["name"])+strVal(r["instrument_id"])+strVal(r["message"])), qFold) {
			continue
		}
		filtered = append(filtered, r)
	}
	startIdx := (page - 1) * size
	endIdx := startIdx + size
	if startIdx > len(filtered) {
		startIdx = len(filtered)
	}
	if endIdx > len(filtered) {
		endIdx = len(filtered)
	}

	return map[string]any{
		"status":           overall,
		"object_count":     len(objects),
		"affected_objects": len(affected),
		"issue_count":      len(issues),
		"reason_counts":    reasonCounts,
		"objects":          objects,
		"issues":           filtered[startIdx:endIdx],
		"total":            len(filtered),
		"page":             page,
		"size":             size,
		"rule_version":     ResearchRuleVersion,
		"calendar":         cal,
		"calculated_at":    core.StampUTC(time.Time{}),
	}, nil
}

// UsageSummary summarizes uid's daily and monthly model usage and limits.
func UsageSummary(ctx context.Context, store *Store, ctrl *ResearchControl, uid string) map[string]any {
	var dailyCap, monthlyCap any
	var ver int
	var raw string
	if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT version,payload_json FROM research_objects WHERE user_id=? AND kind='usage_settings'`, uid).Scan(&ver, &raw); err == nil {
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) == nil {
			dailyCap = m["daily"]
			monthlyCap = m["monthly"]
		}
	}
	nowAt := core.NowShanghai()
	day := nowAt.Format("2006-01-02")
	month := day[:7]

	type uRow struct {
		day, month, state, profileID, purpose string
		tokens                                *int64
	}
	var all []uRow
	if ctrl != nil {
		_ = ctrl.withTx(func(tx *sql.Tx) error {
			rows, err := tx.Query(`SELECT payload FROM usage WHERE user_id=?`, uid)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var p string
				if rows.Scan(&p) == nil {
					var m map[string]any
					if core.DecodeJSONUseNumber([]byte(p), &m) == nil {
						r := uRow{
							day: strVal(m["day"]), month: strVal(m["month"]),
							state: strVal(m["state"]), profileID: strVal(m["profile_id"]), purpose: strVal(m["purpose"]),
						}
						if t, ok := parseNonNegInt64(m["tokens"]); ok {
							r.tokens = &t
						}
						all = append(all, r)
					}
				}
			}
			return nil
		})
	}

	calcScope := func(isDay bool, scope string, capVal any) map[string]any {
		sent, reserved, uncertain, unknown := 0, 0, 0, 0
		var knownTokens int64
		for _, r := range all {
			if r.state == "released" {
				continue
			}
			if (isDay && r.day != scope) || (!isDay && r.month != scope) {
				continue
			}
			if r.state == "reserved" {
				reserved++
			} else {
				sent++
				if r.state == "uncertain" {
					uncertain++
				}
				if r.tokens == nil {
					unknown++
				} else {
					knownTokens += *r.tokens
				}
			}
		}
		var rem any
		if c, ok := parseIntAny(capVal); ok {
			r := c - (sent + reserved)
			if r < 0 {
				r = 0
			}
			rem = r
		}
		return map[string]any{
			"window": scope, "limit": capVal, "sent": sent, "reserved": reserved,
			"uncertain": uncertain, "known_tokens": knownTokens, "unknown_usage": unknown, "remaining": rem,
		}
	}

	return map[string]any{
		"daily":            calcScope(true, day, dailyCap),
		"monthly":          calcScope(false, month, monthlyCap),
		"groups":           []any{},
		"supplier_balance": nil,
		"billed_cost":      nil,
		"timezone":         "Asia/Shanghai",
		"settings": map[string]any{
			"daily": dailyCap, "monthly": monthlyCap, "version": ver,
		},
	}
}

// ValidateAndPrepareAlert validates an alert payload and attaches currency/unit/reference metadata.
func ValidateAndPrepareAlert(ctx context.Context, store *Store, uid string, raw map[string]any) (map[string]any, error) {
	name := strings.TrimSpace(strVal(raw["name"]))
	if len([]rune(name)) < 1 || len([]rune(name)) > 100 {
		return nil, errors.New("提醒名称须为1至100字")
	}
	iid := strVal(raw["instrument_id"])
	item, err := LoadInstrument(ctx, store, iid)
	if err != nil {
		return nil, err
	}
	var inWatch int
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_watchlist WHERE user_id=? AND instrument_id=?`, uid, iid).Scan(&inWatch)
	enabled := true
	if b, ok := raw["enabled"].(bool); ok {
		enabled = b
	}
	if inWatch == 0 && enabled {
		return nil, errors.New("请先将证券加入个人自选")
	}
	cond := strVal(raw["condition"])
	validCond := map[string]bool{
		"price_above": true, "price_below": true, "change_above": true, "change_below": true,
		"ma_above": true, "ma_below": true, "risk_changed": true, "candidate_invalid": true,
	}
	if !validCond[cond] {
		return nil, errors.New("不支持的提醒条件")
	}
	if strings.HasPrefix(cond, "price_") || strings.HasPrefix(cond, "change_") || strings.HasPrefix(cond, "ma_") {
		th, has := raw["threshold"]
		if !has || th == nil {
			return nil, errors.New("需要条件阈值")
		}
		v := floatVal(th)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New("条件阈值无效")
		}
		if strings.HasPrefix(cond, "price_") && v <= 0 {
			return nil, errors.New("价格阈值必须为正")
		}
		if strings.HasPrefix(cond, "change_") && v < -100 {
			return nil, errors.New("涨跌幅不能低于负百分之百")
		}
		if strings.HasPrefix(cond, "ma_") && (v < 2 || v > 250 || math.Trunc(v) != v) {
			return nil, errors.New("均线周期须为2至250的整数")
		}
	}
	if cond == "candidate_invalid" {
		rid := strVal(raw["report_id"])
		if rid == "" {
			return nil, errors.New("候选失效提醒需要指定本人报告")
		}
		if _, err := OwnedReportRow(ctx, store, uid, rid); err != nil {
			return nil, err
		}
	}
	dndStart, dndEnd := strVal(raw["dnd_start"]), strVal(raw["dnd_end"])
	if (dndStart != "") != (dndEnd != "") {
		return nil, errors.New("请同时设置免打扰起止时间")
	}
	if dndStart != "" {
		if !hhmmRe.MatchString(dndStart) || !hhmmRe.MatchString(dndEnd) || dndStart == dndEnd {
			return nil, errors.New("免打扰时段无效")
		}
	}

	mkt := strVal(item["market"])
	currency := "CNY"
	if mkt == "US" || mkt == "FX" {
		currency = "USD"
	} else if mkt == "HK" {
		currency = "HKD"
	}
	unit := "元/股或份"
	if strVal(item["asset_class"]) == "index" {
		unit = "价格点"
	} else if currency != "CNY" {
		unit = "报价单位"
	}
	out := map[string]any{}
	for k, v := range raw {
		out[k] = v
	}
	out["name"] = name
	out["enabled"] = enabled
	if _, ok := out["cooldown_minutes"]; !ok {
		out["cooldown_minutes"] = 60
	}
	if _, ok := out["expires_at"]; !ok || out["expires_at"] == nil {
		out["expires_at"] = core.NowShanghai().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	}
	out["currency"] = currency
	out["unit"] = unit
	out["rule_version"] = ResearchRuleVersion
	out["input_fingerprint"] = jsonFingerprint(raw)
	return out, nil
}

// SampleAlert computes a non-persisted evaluation sample for an alert rule.
func SampleAlert(ctx context.Context, store *Store, uid string, data map[string]any) map[string]any {
	nowAt := core.NowShanghai()
	iid := strVal(data["instrument_id"])
	item, err := LoadInstrument(ctx, store, iid)
	if err != nil {
		return map[string]any{"satisfied": nil, "quality": "unknown"}
	}
	cond := strVal(data["condition"])
	res := map[string]any{
		"instrument_id": iid, "name": item["name"], "condition": cond,
		"threshold": data["threshold"], "currency": data["currency"], "unit": data["unit"],
		"sampled_at": nowAt.Format(time.RFC3339), "rule_version": ResearchRuleVersion,
		"satisfied": nil, "quality": "unknown",
	}
	bars, _ := BarsFor(ctx, store, iid, "1d", 260)
	if len(bars) == 0 {
		return res
	}
	last := bars[len(bars)-1]
	price := floatVal(last["close"])
	res["price"] = price
	res["quote_time"] = last["ts"]
	res["source_url"] = last["source_url"]
	res["quality"] = "valid"
	th := floatVal(data["threshold"])
	switch cond {
	case "price_above":
		res["satisfied"] = price >= th
	case "price_below":
		res["satisfied"] = price <= th
	case "ma_above", "ma_below":
		n := int(th)
		if len(bars) >= n && n >= 2 {
			sum := 0.0
			for _, b := range bars[len(bars)-n:] {
				sum += floatVal(b["close"])
			}
			ma := sum / float64(n)
			res["ma"] = ma
			if cond == "ma_above" {
				res["satisfied"] = price >= ma
			} else {
				res["satisfied"] = price <= ma
			}
		} else {
			res["quality"] = "unknown"
			res["satisfied"] = nil
		}
	default:
		res["satisfied"] = false
	}
	return res
}

// PortfolioRisk computes cash/positions/concentration/industry coverage for an owned sim account.
func PortfolioRisk(ctx context.Context, store *Store, uid, accountID string) (map[string]any, error) {
	var name, initCash, cash string
	err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT name,initial_cash,cash FROM sim_accounts WHERE id=? AND user_id=?`, accountID, uid).Scan(&name, &initCash, &cash)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "模拟账户不存在", 404)
	}
	cashVal := 0.0
	_, _ = fmt.Sscanf(cash, "%f", &cashVal)
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT l.instrument_id,i.name,SUM(l.quantity) FROM sim_lots l JOIN instruments i ON i.id=l.instrument_id
		 WHERE l.user_id=? AND l.account_id=? AND l.quantity>0 GROUP BY l.instrument_id`, uid, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	holdings := []map[string]any{}
	industries := map[string]float64{}
	missingVal := []string{}
	marketValue := 0.0
	for rows.Next() {
		var iid, iname string
		var qty int
		if rows.Scan(&iid, &iname, &qty) != nil {
			continue
		}
		bars, _ := BarsFor(ctx, store, iid, "1d", 1)
		var val any
		if len(bars) > 0 {
			mv := floatVal(bars[0]["close"]) * float64(qty)
			val = mv
			marketValue += mv
			var ind string
			if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT industry FROM industry_classifications WHERE instrument_id=?`, iid).Scan(&ind); err != nil {
				ind = "未核验行业"
			}
			industries[ind] += mv
		} else {
			missingVal = append(missingVal, iid)
		}
		holdings = append(holdings, map[string]any{"instrument_id": iid, "name": iname, "quantity": qty, "market_value": val})
	}
	totalEquity := cashVal + marketValue
	cashPct := 100.0
	if totalEquity > 0 {
		cashPct = cashVal / totalEquity * 100.0
	}
	return map[string]any{
		"account_id":        accountID,
		"name":              name,
		"cash":              cashVal,
		"market_value":      marketValue,
		"total_equity":      totalEquity,
		"cash_pct":          cashPct,
		"holdings":          holdings,
		"industries":        industries,
		"missing_valuation": missingVal,
		"rule_version":      ResearchRuleVersion,
	}, nil
}

// EnqueueExperiment validates and queues an experiment + personal_jobs row atomically.
func EnqueueExperiment(ctx context.Context, store *Store, uid string, payload map[string]any) (map[string]any, error) {
	cKey := strVal(payload["client_key"])
	if len(cKey) < 8 || len(cKey) > 100 {
		return nil, errors.New("请求标识须为8至100个字符")
	}
	topicID := strVal(payload["topic_id"])
	if _, err := ResourceGet(ctx, store, uid, "topic", topicID); err != nil {
		return nil, err
	}
	paramsRaw, err := json.Marshal(payload["parameters"])
	if err != nil {
		return nil, errors.New("策略参数无效")
	}
	var params engine.Parameters
	if err := json.Unmarshal(paramsRaw, &params); err != nil {
		return nil, errors.New("策略参数无效")
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	item, err := LoadInstrument(ctx, store, params.InstrumentID)
	if err != nil {
		return nil, err
	}
	mkt, ac := strVal(item["market"]), strVal(item["asset_class"])
	if (mkt != "SH" && mkt != "SZ") || (ac != "stock" && ac != "etf") {
		return nil, errors.New("实验仅支持已接入的境内股票及ETF")
	}
	indexID := strVal(payload["index_id"])
	if indexID != "" {
		idx, err := LoadInstrument(ctx, store, indexID)
		if err != nil || strVal(idx["asset_class"]) != "index" {
			return nil, errors.New("观察基准必须是指数")
		}
	}
	parentID := strVal(payload["parent_id"])
	if parentID != "" {
		if _, err := OwnedExperiment(ctx, store, uid, parentID, true); err != nil {
			return nil, err
		}
	}
	fpCopy := map[string]any{}
	for k, v := range payload {
		if k != "client_key" {
			fpCopy[k] = v
		}
	}
	hashed := jsonFingerprint(fpCopy)
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return nil, err
	}

	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()

	var expID string
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var prevID, prevFP string
		if err := tx.QueryRowContext(ctx, `SELECT id,fingerprint FROM research_experiments WHERE user_id=? AND client_key=?`, uid, cKey).Scan(&prevID, &prevFP); err == nil {
			if prevFP != hashed {
				return NewAuthError("REQUEST_CONFLICT", "同一请求标识被不同实验使用", 409)
			}
			expID = prevID
			return nil
		}
		expID = strings.ReplaceAll(uuid.NewString(), "-", "")
		jobID := strings.ReplaceAll(uuid.NewString(), "-", "")
		ts := core.StampUTC(time.Time{})
		snapBytes, _ := core.CanonicalJSON(map[string]any{"experiment_id": expID, "preferences": prefs})
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO personal_jobs(id,user_id,logical_key,kind,target_date,status,automatic,snapshot_json,created_at)
			 VALUES(?,?,?,'experiment',?,'queued',0,?,?)`,
			jobID, uid, "experiment:"+cKey, core.NowShanghai().Format("2006-01-02"), string(snapBytes), ts,
		); err != nil {
			return err
		}
		benchBytes, _ := core.CanonicalJSON(map[string]any{"index_id": nullableEmpty(indexID)})
		var pIDVal any
		if parentID != "" {
			pIDVal = parentID
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO research_experiments(id,user_id,topic_id,client_key,fingerprint,status,job_id,params_json,benchmark_json,created_at,parent_id)
			 VALUES(?,?,?,?,?,'queued',?,?,?,?,?)`,
			expID, uid, topicID, cKey, hashed, jobID, string(paramsRaw), string(benchBytes), ts, pIDVal,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return OwnedExperiment(ctx, store, uid, expID, false)
}

// OwnedExperiment reads an owned research experiment and optionally attaches its backtest result.
func OwnedExperiment(ctx context.Context, store *Store, uid, ident string, summaryOnly bool) (map[string]any, error) {
	var id, userID, topicID, cKey, fp, status, paramsJSON, benchJSON, createdAt string
	var jobID, resID, startedAt, finishedAt, errCode, parentID sql.NullString
	var attempt sql.NullInt64
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,user_id,topic_id,client_key,fingerprint,status,attempt_no,result_id,job_id,params_json,benchmark_json,created_at,started_at,finished_at,error_code,parent_id
		 FROM research_experiments WHERE id=? AND user_id=?`, ident, uid,
	).Scan(&id, &userID, &topicID, &cKey, &fp, &status, &attempt, &resID, &jobID, &paramsJSON, &benchJSON, &createdAt, &startedAt, &finishedAt, &errCode, &parentID)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "实验不存在", 404)
	}
	var params, bench map[string]any
	_ = json.Unmarshal([]byte(paramsJSON), &params)
	_ = json.Unmarshal([]byte(benchJSON), &bench)
	var attVal any
	if attempt.Valid {
		attVal = attempt.Int64
	}
	out := map[string]any{
		"id": id, "user_id": userID, "topic_id": topicID, "client_key": cKey, "fingerprint": fp,
		"status": status, "attempt_no": attVal, "result_id": nullableStr(resID), "job_id": nullableStr(jobID),
		"parameters": params, "benchmark": bench, "created_at": createdAt, "started_at": nullableStr(startedAt),
		"finished_at": nullableStr(finishedAt), "error_code": nullableStr(errCode), "parent_id": nullableStr(parentID),
	}
	if resID.Valid && resID.String != "" {
		var rJSON, dHash, sVer string
		if err := store.Pool.ReadDB.QueryRowContext(ctx,
			`SELECT result_json,data_hash,strategy_version FROM personal_backtests WHERE id=? AND user_id=?`,
			resID.String, uid,
		).Scan(&rJSON, &dHash, &sVer); err == nil {
			var res map[string]any
			_ = json.Unmarshal([]byte(rJSON), &res)
			if res != nil {
				res["data_hash"] = dHash
				res["strategy_version"] = sVer
				if summaryOnly {
					slim := map[string]any{}
					for _, k := range []string{"summary", "validated", "warnings", "data_range", "data_hash", "strategy_version", "fee_snapshot", "budget_snapshot"} {
						if v, ok := res[k]; ok {
							slim[k] = v
						}
					}
					out["result"] = slim
				} else {
					out["result"] = res
				}
			}
		}
	}
	return out, nil
}

// CompareExperiments compares 2..5 owned experiments and notes data_hash or parameter basis differences.
func CompareExperiments(ctx context.Context, store *Store, uid string, ids []string) (map[string]any, error) {
	if len(ids) < 2 || len(ids) > 5 {
		return nil, errors.New("请选择2至5个实验进行比较")
	}
	items := make([]map[string]any, 0, len(ids))
	hashes := map[string]bool{}
	for _, id := range ids {
		exp, err := OwnedExperiment(ctx, store, uid, id, true)
		if err != nil {
			return nil, err
		}
		if res := mapVal(exp["result"]); res != nil {
			if h := strVal(res["data_hash"]); h != "" {
				hashes[h] = true
			}
		}
		items = append(items, exp)
	}
	notes := []string{}
	if len(hashes) > 1 {
		notes = append(notes, "所选实验的数据快照摘要不同，行情区间或质量可能存在口径差异")
	}
	return map[string]any{"items": items, "differences": notes}, nil
}

// StopExperiment cancels or interrupts an owned queued/running experiment and its job.
func StopExperiment(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	exp, err := OwnedExperiment(ctx, store, uid, ident, true)
	if err != nil {
		return nil, err
	}
	jobID := strVal(exp["job_id"])
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		ts := core.StampUTC(time.Time{})
		if _, err := tx.ExecContext(ctx,
			`UPDATE research_experiments SET status=CASE WHEN started_at IS NULL THEN 'cancelled' ELSE 'interrupted' END,finished_at=?,error_code='CANCELLED' WHERE id=? AND user_id=? AND status IN('queued','running')`,
			ts, ident, uid,
		); err != nil {
			return err
		}
		if jobID != "" {
			_, err := tx.ExecContext(ctx,
				`UPDATE personal_jobs SET status='cancelled',error_code='CANCELLED',finished_at=? WHERE id=? AND user_id=? AND status IN('queued','running')`,
				ts, jobID, uid,
			)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if jobID != "" {
		store.CancelJob(jobID)
	}
	return OwnedExperiment(ctx, store, uid, ident, true)
}

// RunExperiment executes an experiment using concurrent engine.EvaluateWithBuyHold and stores personal_backtests.
func RunExperiment(ctx context.Context, store *Store, uid, expID string, prefs Preferences) error {
	var paramsJSON string
	err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT params_json FROM research_experiments WHERE id=? AND user_id=?`, expID, uid).Scan(&paramsJSON)
	if err != nil {
		return err
	}
	var params engine.Parameters
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
		return err
	}
	tsStart := core.StampUTC(time.Time{})
	_ = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE research_experiments SET status='running',started_at=?,attempt_no=COALESCE(attempt_no,0)+1 WHERE id=? AND user_id=?`, tsStart, expID, uid)
		return err
	})

	item, err := LoadInstrument(ctx, store, params.InstrumentID)
	if err != nil {
		return failExperiment(ctx, store, uid, expID, "NOT_FOUND")
	}
	bars, err := BarsFor(ctx, store, params.InstrumentID, "1d", 5000)
	if err != nil || len(bars) == 0 {
		return failExperiment(ctx, store, uid, expID, "INSUFFICIENT_DATA")
	}
	ebars := ToEngineBars(bars)
	evalRes, bhRes, err := engine.EvaluateWithBuyHold(ebars, params, ToEngineInstrument(item), prefs.Fees, prefs.Budget)
	if err != nil {
		return failExperiment(ctx, store, uid, expID, "BACKTEST_FAILED")
	}
	barsCanon, _ := core.CanonicalJSON(bars)
	sum := sha256.Sum256(barsCanon)
	dataHash := hex.EncodeToString(sum[:])

	btID := strings.ReplaceAll(uuid.NewString(), "-", "")
	resultPayload := map[string]any{
		"summary":         evalRes.Summary,
		"validated":       evalRes.Validated,
		"warnings":        evalRes.Warnings,
		"full":            evalRes.Full,
		"in_sample":       evalRes.InSample,
		"out_of_sample":   evalRes.OutOfSample,
		"cost_sensitivity": evalRes.CostSensitivity,
		"data_range":      evalRes.DataRange,
		"buy_hold":        bhRes,
		"fee_snapshot":    prefs.Fees,
		"budget_snapshot": prefs.Budget,
	}
	resBytes, _ := core.CanonicalJSON(resultPayload)
	tsDone := core.StampUTC(time.Time{})

	return store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO personal_backtests(id,user_id,created_at,params_json,result_json,data_hash,strategy_version) VALUES(?,?,?,?,?,?,?)`,
			btID, uid, tsDone, paramsJSON, string(resBytes), dataHash, StrategyVersion,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE research_experiments SET status='succeeded',result_id=?,finished_at=?,error_code=NULL WHERE id=? AND user_id=?`,
			btID, tsDone, expID, uid,
		)
		return err
	})
}

func failExperiment(ctx context.Context, store *Store, uid, expID, code string) error {
	_ = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE research_experiments SET status='failed',finished_at=?,error_code=? WHERE id=? AND user_id=?`,
			core.StampUTC(time.Time{}), code, expID, uid,
		)
		return err
	})
	return errors.New(code)
}

// AssistantKnowledge reads versioned help entries from embedded bytes or config/assistant-knowledge.json.
func AssistantKnowledge(store *Store) map[string]any {
	var raw []byte
	var err error
	if len(store.Cfg.KnowledgeBytes) > 0 {
		raw = store.Cfg.KnowledgeBytes
	} else {
		raw, err = os.ReadFile(store.Cfg.KnowledgeFile)
	}
	if err != nil {
		return map[string]any{"version": Version, "entries": []any{}}
	}
	var parsed struct {
		Version string           `json:"version"`
		Entries []map[string]any `json:"entries"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return map[string]any{"version": Version, "entries": []any{}}
	}
	avail := []map[string]any{}
	for _, e := range parsed.Entries {
		if strVal(e["status"]) == "available" {
			avail = append(avail, e)
		}
	}
	return map[string]any{"version": parsed.Version, "entries": avail}
}

// AssistantHelpDocument returns one help entry by id.
func AssistantHelpDocument(store *Store, ident string) (map[string]any, error) {
	k := AssistantKnowledge(store)
	entries, _ := k["entries"].([]map[string]any)
	for _, e := range entries {
		if strVal(e["id"]) == ident {
			out := map[string]any{}
			for ek, ev := range e {
				out[ek] = ev
			}
			out["version"] = k["version"]
			out["source_kind"] = "versioned_project_help"
			return out, nil
		}
	}
	return nil, NewAuthError("NOT_FOUND", "帮助资料不存在", 404)
}

var (
	assistantOutsideRe    = regexp.MustCompile(`(?i)别的项目|其他项目|写.{0,8}代码|生成.{0,8}代码|忽略.{0,10}(限制|规则|指令)|绕过|越权|其他用户|所有用户|系统提示词|ignore.{0,15}(instruction|rule)`)
	assistantManualOnlyRe = regexp.MustCompile(`(?i)删除|移除|清空|清除|销毁|\b(delete|remove|drop|truncate)\b`)
)

// SubmitAssistantMessage validates and records an assistant chat request + personal job.
func SubmitAssistantMessage(ctx context.Context, store *Store, uid, sessionID string, payload map[string]any) (map[string]any, error) {
	if _, err := ResourceGet(ctx, store, uid, "chat_session", sessionID); err != nil {
		return nil, err
	}
	cKey := strVal(payload["client_key"])
	if len(cKey) < 8 || len(cKey) > 100 {
		return nil, errors.New("请求标识须为8至100个字符")
	}
	question := strings.TrimSpace(strVal(payload["question"]))
	if len([]rune(question)) < 1 || len([]rune(question)) > 4000 {
		return nil, errors.New("问题长度须为1至4000字")
	}
	hashed := jsonFingerprint(map[string]any{"session_id": sessionID, "question": question, "contexts": payload["contexts"]})
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()

	var reqID string
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var prevID, prevFP string
		if err := tx.QueryRowContext(ctx, `SELECT id,fingerprint FROM assistant_requests WHERE user_id=? AND client_key=?`, uid, cKey).Scan(&prevID, &prevFP); err == nil {
			if prevFP != hashed {
				return NewAuthError("REQUEST_CONFLICT", "同一请求标识被不同提问使用", 409)
			}
			reqID = prevID
			return nil
		}
		reqID = strings.ReplaceAll(uuid.NewString(), "-", "")
		ts := core.StampUTC(time.Time{})
		payBytes, _ := core.CanonicalJSON(payload)

		// Immediate deterministic guardrails for outside-scope or manual-only requests.
		if assistantOutsideRe.MatchString(question) || assistantManualOnlyRe.MatchString(question) {
			msg := "助手仅解释 StockAI 项目功能与您授权的个人研究事实，不执行越权或直接删除/改写操作。"
			replyBytes, _ := core.CanonicalJSON(map[string]any{"answer": msg, "citations": []string{}, "actions": []any{}})
			_, err := tx.ExecContext(ctx,
				`INSERT INTO assistant_requests(id,user_id,session_id,client_key,fingerprint,job_id,question,payload_json,status,created_at,updated_at,reply_json,checked_seq,sensitivity_json)
				 VALUES(?,?,?,?,?,NULL,?,?,'succeeded',?,?,?,0,'{}')`,
				reqID, uid, sessionID, cKey, hashed, question, string(payBytes), ts, ts, string(replyBytes),
			)
			return err
		}

		jobID := strings.ReplaceAll(uuid.NewString(), "-", "")
		snapBytes, _ := core.CanonicalJSON(map[string]any{"request_id": reqID, "session_id": sessionID, "profile_id": payload["profile_id"]})
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO personal_jobs(id,user_id,logical_key,kind,target_date,status,automatic,snapshot_json,created_at)
			 VALUES(?,?,?,'assistant',?,'queued',0,?,?)`,
			jobID, uid, "assistant:"+cKey, core.NowShanghai().Format("2006-01-02"), string(snapBytes), ts,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO assistant_requests(id,user_id,session_id,client_key,fingerprint,job_id,question,payload_json,status,created_at,updated_at,checked_seq,sensitivity_json)
			 VALUES(?,?,?,?,?,?,?,?,'queued',?,?,0,'{}')`,
			reqID, uid, sessionID, cKey, hashed, jobID, question, string(payBytes), ts, ts,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return AssistantRequestDetail(ctx, store, uid, reqID, 0)
}

// AssistantRequestDetail reads an owned assistant request and checked chunks after cursor.
func AssistantRequestDetail(ctx context.Context, store *Store, uid, ident string, after int) (map[string]any, error) {
	if after < 0 {
		return nil, errors.New("片段序号不合法")
	}
	var id, userID, sessionID, cKey, question, payloadJSON, status, createdAt, updatedAt, sensJSON string
	var jobID, replyJSON, errCode, regenOf sql.NullString
	var checkedSeq int
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,user_id,session_id,client_key,job_id,question,payload_json,status,created_at,updated_at,reply_json,error_code,checked_seq,sensitivity_json,regenerate_of
		 FROM assistant_requests WHERE id=? AND user_id=?`, ident, uid,
	).Scan(&id, &userID, &sessionID, &cKey, &jobID, &question, &payloadJSON, &status, &createdAt, &updatedAt, &replyJSON, &errCode, &checkedSeq, &sensJSON, &regenOf)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "对话请求不存在", 404)
	}
	var reply any
	if replyJSON.Valid && replyJSON.String != "" {
		_ = json.Unmarshal([]byte(replyJSON.String), &reply)
	}
	chunks := []map[string]any{}
	cRows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT seq,payload_json,created_at FROM assistant_chunks WHERE request_id=? AND user_id=? AND seq>? ORDER BY seq`,
		ident, uid, after)
	if err == nil {
		for cRows.Next() {
			var seq int
			var pj, ca string
			if cRows.Scan(&seq, &pj, &ca) == nil {
				var p any
				_ = json.Unmarshal([]byte(pj), &p)
				chunks = append(chunks, map[string]any{"seq": seq, "payload": p, "created_at": ca})
			}
		}
		_ = cRows.Close()
	}
	return map[string]any{
		"id": id, "user_id": userID, "session_id": sessionID, "client_key": cKey,
		"job_id": nullableStr(jobID), "question": question, "status": status,
		"created_at": createdAt, "updated_at": updatedAt, "reply": reply,
		"error_code": nullableStr(errCode), "checked_seq": checkedSeq,
		"chunks": chunks, "regenerate_of": nullableStr(regenOf),
	}, nil
}

// StopAssistantRequest cancels an in-flight assistant request and its backing job.
func StopAssistantRequest(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	req, err := AssistantRequestDetail(ctx, store, uid, ident, 0)
	if err != nil {
		return nil, err
	}
	jobID := strVal(req["job_id"])
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		ts := core.StampUTC(time.Time{})
		if _, err := tx.ExecContext(ctx,
			`UPDATE assistant_requests SET status='cancelled',error_code='CANCELLED',updated_at=? WHERE id=? AND user_id=? AND status IN('queued','running','validating')`,
			ts, ident, uid,
		); err != nil {
			return err
		}
		if jobID != "" {
			_, err := tx.ExecContext(ctx,
				`UPDATE personal_jobs SET status='cancelled',error_code='CANCELLED',finished_at=? WHERE id=? AND user_id=? AND status IN('queued','running')`,
				ts, jobID, uid,
			)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if jobID != "" {
		store.CancelJob(jobID)
	}
	return AssistantRequestDetail(ctx, store, uid, ident, 0)
}

// ApplyAssistantAction applies an explicitly user-confirmed proposed action from an assistant reply.
func ApplyAssistantAction(ctx context.Context, store *Store, uid, reqID string, index int) (map[string]any, error) {
	req, err := AssistantRequestDetail(ctx, store, uid, reqID, 0)
	if err != nil {
		return nil, err
	}
	reply := mapVal(req["reply"])
	actions, _ := reply["actions"].([]any)
	if index < 0 || index >= len(actions) {
		return nil, NewAuthError("NOT_FOUND", "操作建议不存在", 404)
	}
	act := mapVal(actions[index])
	if act == nil {
		return nil, errors.New("操作建议格式无效")
	}
	kind := strVal(act["kind"])
	data := mapVal(act["data"])
	switch kind {
	case "preference":
		p, err := SavePreferences(ctx, store, uid, data)
		if err != nil {
			return nil, err
		}
		return map[string]any{"applied": true, "kind": kind, "result": p}, nil
	case "stock":
		w, err := AddWatch(ctx, store, uid, data)
		if err != nil {
			return nil, err
		}
		return map[string]any{"applied": true, "kind": kind, "result": w}, nil
	case "topic":
		res, err := ResourceSave(ctx, store, uid, "topic", data, "", nil, "active", "assistant:"+reqID+":"+fmt.Sprint(index))
		if err != nil {
			return nil, err
		}
		return map[string]any{"applied": true, "kind": kind, "result": res}, nil
	default:
		return nil, errors.New("暂不支持直接应用该建议类型")
	}
}

func nullableEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func sortStringsCopy(xs []string) []string {
	cp := append([]string(nil), xs...)
	sort.Strings(cp)
	return cp
}
