package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
)

// ModelPresets matches backend/cloud/models.py PRESETS.
var ModelPresets = map[string]map[string]string{
	"cn": {
		"base_url": "https://api.minimax.cn/v1",
		"model":    "MiniMax-M3.1-Flash",
		"label":    "MiniMax 国内站 · 订阅 Key",
	},
	"global": {
		"base_url": "https://api.minimax.io/v1",
		"model":    "MiniMax-M3.1-Flash",
		"label":    "MiniMax 国际站 · M Plan Key",
	},
}

// ProfileInput matches backend/cloud/models.py ProfileInput.
type ProfileInput struct {
	Name                   string  `json:"name"`
	Provider               string  `json:"provider"`
	Region                 string  `json:"region"`
	BaseURL                string  `json:"base_url"`
	Model                  string  `json:"model"`
	APIKey                 *string `json:"api_key"`
	RemoveKey              bool    `json:"remove_key"`
	Active                 *bool   `json:"active"`
	AllowSimulationSummary bool    `json:"allow_simulation_summary"`
	AllowTradeDetails      bool    `json:"allow_trade_details"`
	ContextWindow          int     `json:"context_window"`
	OutputLimit            int     `json:"output_limit"`
}

var whitespaceRe = regexp.MustCompile(`[\r\n\s]`)

// ParseAndValidateProfileInput applies defaults and strict provider/SSRF/key validation.
func ParseAndValidateProfileInput(raw []byte, desktopMode bool, resolveDNS bool) (ProfileInput, error) {
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return ProfileInput{}, errors.New("模型配置格式无效")
	}
	allowed := map[string]bool{
		"name": true, "provider": true, "region": true, "base_url": true, "model": true,
		"api_key": true, "remove_key": true, "active": true, "allow_simulation_summary": true,
		"allow_trade_details": true, "context_window": true, "output_limit": true,
	}
	for k := range rawMap {
		if !allowed[k] {
			return ProfileInput{}, errors.New("模型配置包含不允许的字段")
		}
	}
	in := ProfileInput{
		Provider:      "minimax",
		Region:        "cn",
		Model:         "MiniMax-M3.1-Flash",
		ContextWindow: 16384,
		OutputLimit:   4096,
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return ProfileInput{}, errors.New("模型配置格式无效")
	}
	if in.Active == nil {
		t := true
		in.Active = &t
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Model = strings.TrimSpace(in.Model)
	if len([]rune(in.Name)) < 1 || len([]rune(in.Name)) > 80 {
		return ProfileInput{}, errors.New("配置名称须为1至80个字符")
	}
	if len([]rune(in.Model)) < 1 || len([]rune(in.Model)) > 150 {
		return ProfileInput{}, errors.New("模型名称须为1至150个字符")
	}
	if in.ContextWindow < 1024 || in.ContextWindow > 1000000 {
		return ProfileInput{}, errors.New("上下文窗口须在1024至1000000之间")
	}
	if in.OutputLimit < 128 || in.OutputLimit > 4096 {
		return ProfileInput{}, errors.New("输出上限须在128至4096之间")
	}

	switch in.Provider {
	case "minimax":
		preset, ok := ModelPresets[in.Region]
		if !ok {
			return ProfileInput{}, errors.New("请选择国内站或国际站")
		}
		in.BaseURL = preset["base_url"]
	case "openai_compatible":
		cleaned, err := ai.ValidateCloudAddress(in.BaseURL)
		if err != nil {
			return ProfileInput{}, err
		}
		in.BaseURL = cleaned
		in.Region = "custom"
	case "local_openai":
		if !desktopMode {
			return ProfileInput{}, errors.New("本机 OpenAI 兼容服务仅能在桌面端使用")
		}
		cleaned, err := ai.ValidateLocalOpenAIAddress(in.BaseURL)
		if err != nil {
			return ProfileInput{}, err
		}
		in.BaseURL = cleaned
		in.Region = "local"
	case "ollama":
		in.BaseURL = ""
		in.Region = "server"
		if in.APIKey != nil && *in.APIKey != "" {
			return ProfileInput{}, errors.New("服务器 Ollama 不使用个人 API Key")
		}
	default:
		return ProfileInput{}, errors.New("不支持的模型服务")
	}

	if in.APIKey != nil && *in.APIKey != "" {
		k := *in.APIKey
		if len(k) < 8 || len(k) > 1024 || whitespaceRe.MatchString(k) {
			return ProfileInput{}, errors.New("Key 格式无效")
		}
		if strings.Contains(in.Name, k) || strings.Contains(in.BaseURL, k) || strings.Contains(in.Model, k) {
			return ProfileInput{}, errors.New("配置名称、地址或模型名称中不能填写 Key")
		}
	}
	return in, nil
}

// ProfileRows returns sanitized model profile records for uid matching backend/cloud/models.py profile_rows().
func ProfileRows(ctx context.Context, store *Store, uid string) ([]map[string]any, error) {
	if uid == "" {
		return nil, errors.New("必须指定用户")
	}
	var defaultID sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT default_profile_id FROM user_settings WHERE user_id=?`, uid).Scan(&defaultID)

	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT p.id,p.user_id,p.name,p.current_version,p.active,p.needs_reconnect,p.created_at,
		        v.provider,v.region,v.base_url,v.model,v.allow_summary,v.allow_trades,
		        c.key_hint,c.revoked_at,CASE WHEN c.envelope_json IS NOT NULL THEN 1 ELSE 0 END AS key_present
		 FROM model_profiles p
		 JOIN model_profile_versions v ON v.profile_id=p.id AND v.version=p.current_version
		 LEFT JOIN model_credentials c ON c.id=v.credential_id
		 WHERE p.user_id=? ORDER BY p.created_at`, uid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []map[string]any{}
	for rows.Next() {
		var id, userID, name, createdAt, provider, region, baseURL, model string
		var curVer, active, needsReconnect, allowSummary, allowTrades, keyPresent int
		var keyHint, revokedAt sql.NullString
		if err := rows.Scan(&id, &userID, &name, &curVer, &active, &needsReconnect, &createdAt,
			&provider, &region, &baseURL, &model, &allowSummary, &allowTrades,
			&keyHint, &revokedAt, &keyPresent); err != nil {
			return nil, err
		}
		ctxWin, outLim := 16384, 4096
		_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT context_window,output_limit FROM model_context_limits WHERE profile_id=? AND version=?`, id, curVer).Scan(&ctxWin, &outLim)

		credStatus := "missing"
		if provider == "ollama" || (provider == "local_openai" && keyPresent == 0) {
			credStatus = "not_required"
		} else if keyPresent == 1 && !revokedAt.Valid {
			credStatus = "configured"
		}
		out = append(out, map[string]any{
			"id":                       id,
			"user_id":                  userID,
			"name":                     name,
			"current_version":          curVer,
			"active":                   active != 0,
			"needs_reconnect":          needsReconnect != 0,
			"created_at":               createdAt,
			"provider":                 provider,
			"region":                   region,
			"base_url":                 baseURL,
			"model":                    model,
			"key_hint":                 keyHint.String,
			"context_window":           ctxWin,
			"output_limit":             outLim,
			"is_default":               defaultID.Valid && defaultID.String == id,
			"allow_simulation_summary": allowSummary != 0,
			"allow_trade_details":      allowTrades != 0,
			"credential_status":        credStatus,
		})
	}
	return out, rows.Err()
}

// SaveProfile creates or updates a versioned model profile and seals its API key with purpose="model-key".
func SaveProfile(ctx context.Context, store *Store, keys *core.Keyring, uid string, in ProfileInput, ident string) (map[string]any, error) {
	updating := ident != ""
	if !updating {
		ident = strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()

	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
		}
		var oldCurVer, oldNeedsReconnect int
		oldErr := tx.QueryRowContext(ctx, `SELECT current_version,needs_reconnect FROM model_profiles WHERE id=? AND user_id=?`, ident, uid).Scan(&oldCurVer, &oldNeedsReconnect)
		hasOld := oldErr == nil
		if updating && !hasOld {
			return NewAuthError("NOT_FOUND", "模型配置不存在", 404)
		}
		ts := core.StampUTC(time.Time{})
		var version int
		var credID sql.NullString
		var prevProvider, prevBaseURL string

		if hasOld {
			version = oldCurVer + 1
			if err := tx.QueryRowContext(ctx, `SELECT provider,base_url,credential_id FROM model_profile_versions WHERE profile_id=? AND version=?`, ident, oldCurVer).Scan(&prevProvider, &prevBaseURL, &credID); err != nil {
				return err
			}
		} else {
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_profiles WHERE user_id=?`, uid).Scan(&cnt)
			if cnt >= 20 {
				return NewAuthError("PROFILE_LIMIT", "最多保存20套模型配置", 400)
			}
			version = 1
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO model_profiles(id,user_id,name,current_version,active,needs_reconnect,created_at) VALUES(?,?,?,?,?,0,?)`,
				ident, uid, in.Name, version, boolToInt(*in.Active), ts,
			); err != nil {
				return err
			}
		}

		hasKeyInput := in.APIKey != nil && *in.APIKey != ""
		if in.RemoveKey || hasKeyInput || in.Provider == "ollama" || (hasOld && (prevProvider != in.Provider || prevBaseURL != in.BaseURL)) {
			if _, err := tx.ExecContext(ctx, `UPDATE model_credentials SET revoked_at=?,envelope_json=NULL WHERE profile_id=? AND revoked_at IS NULL`, ts, ident); err != nil {
				return err
			}
			credID = sql.NullString{}
		}
		if hasKeyInput {
			newCredID := strings.ReplaceAll(uuid.NewString(), "-", "")
			keyVal := *in.APIKey
			sealed, err := keys.Seal(keyVal, store.SiteID, uid, newCredID, "model-key")
			if err != nil {
				return err
			}
			hint := "••••" + keyVal[len(keyVal)-4:]
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO model_credentials(id,user_id,profile_id,envelope_json,key_hint,revoked_at,created_at) VALUES(?,?,?,?,?,NULL,?)`,
				newCredID, uid, ident, sealed, hint, ts,
			); err != nil {
				return err
			}
			credID = sql.NullString{String: newCredID, Valid: true}
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO model_profile_versions(profile_id,version,provider,region,base_url,model,credential_id,allow_summary,allow_trades,created_at)
			 VALUES(?,?,?,?,?,?,?,?,?,?)`,
			ident, version, in.Provider, in.Region, in.BaseURL, in.Model, credID, boolToInt(in.AllowSimulationSummary), boolToInt(in.AllowTradeDetails), ts,
		); err != nil {
			return err
		}
		cappedOut := in.OutputLimit
		if third := max(128, in.ContextWindow/3); cappedOut > third {
			cappedOut = third
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO model_context_limits(profile_id,version,context_window,output_limit) VALUES(?,?,?,?)`,
			ident, version, in.ContextWindow, cappedOut,
		); err != nil {
			return err
		}

		keepsKeyless := in.Provider == "ollama" || (in.Provider == "local_openai" && !credID.Valid)
		reconnect := 0
		if !hasKeyInput && !keepsKeyless && hasOld {
			reconnect = oldNeedsReconnect
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE model_profiles SET name=?,current_version=?,active=?,needs_reconnect=? WHERE id=? AND user_id=?`,
			in.Name, version, boolToInt(*in.Active), reconnect, ident, uid,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	rows, err := ProfileRows(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r["id"] == ident {
			return r, nil
		}
	}
	return nil, NewAuthError("NOT_FOUND", "模型配置不存在", 404)
}

// SetDefaultProfile sets or clears uid's default model profile.
func SetDefaultProfile(ctx context.Context, store *Store, uid string, ident *string) error {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	return store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if ident != nil && *ident != "" {
			var found string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM model_profiles WHERE id=? AND user_id=? AND active=1`, *ident, uid).Scan(&found); err != nil {
				return NewAuthError("NOT_FOUND", "模型配置不存在", 404)
			}
			_, err := tx.ExecContext(ctx, `UPDATE user_settings SET default_profile_id=? WHERE user_id=?`, *ident, uid)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE user_settings SET default_profile_id=NULL WHERE user_id=?`, uid)
		return err
	})
}

// RemoveProfile deletes uid's model profile and detaches default references.
func RemoveProfile(ctx context.Context, store *Store, uid, ident string) error {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	return store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var found string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM model_profiles WHERE id=? AND user_id=?`, ident, uid).Scan(&found); err != nil {
			return NewAuthError("NOT_FOUND", "模型配置不存在", 404)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE user_settings SET default_profile_id=NULL WHERE user_id=? AND default_profile_id=?`, uid, ident); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_profile_versions SET credential_id=NULL WHERE profile_id=?`, ident); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM model_profiles WHERE id=? AND user_id=?`, ident, uid)
		return err
	})
}

// ModelSnapshot freezes the active version of a user's model profile for job execution.
func ModelSnapshot(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	if ident == "" {
		var def sql.NullString
		_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT default_profile_id FROM user_settings WHERE user_id=?`, uid).Scan(&def)
		if !def.Valid || def.String == "" {
			return nil, nil
		}
		ident = def.String
	}
	var ver, allowSum, allowTrades int
	var provider, region, baseURL, model string
	var credID sql.NullString
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT v.version,v.provider,v.region,v.base_url,v.model,v.credential_id,v.allow_summary,v.allow_trades
		 FROM model_profiles p JOIN model_profile_versions v ON v.profile_id=p.id AND v.version=p.current_version
		 WHERE p.id=? AND p.user_id=?`, ident, uid,
	).Scan(&ver, &provider, &region, &baseURL, &model, &credID, &allowSum, &allowTrades)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "模型配置不存在", 404)
	}
	ctxWin, outLim := 16384, 4096
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT context_window,output_limit FROM model_context_limits WHERE profile_id=? AND version=?`, ident, ver).Scan(&ctxWin, &outLim)
	var cid any
	if credID.Valid {
		cid = credID.String
	}
	return map[string]any{
		"profile_id":     ident,
		"version":        ver,
		"provider":       provider,
		"region":         region,
		"base_url":       baseURL,
		"model":          model,
		"credential_id":  cid,
		"allow_summary":  allowSum,
		"allow_trades":   allowTrades,
		"context_window": ctxWin,
		"output_limit":   outLim,
	}, nil
}

// ProbeLocalOllama queries a local Ollama server's /api/tags endpoint.
func ProbeLocalOllama(ctx context.Context, baseURL, targetModel string) map[string]any {
	cleaned := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if cleaned == "" {
		cleaned = "http://127.0.0.1:11434"
	}
	client := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleaned+"/api/tags", nil)
	if err != nil {
		return map[string]any{"available": false, "model_installed": false, "models": []string{}, "url": cleaned, "message": "本机 Ollama 地址无效"}
	}
	resp, err := client.Do(req)
	if err != nil {
		return map[string]any{"available": false, "model_installed": false, "models": []string{}, "url": cleaned, "message": "未检测到运行中的本机 Ollama"}
	}
	defer func() { _ = resp.Body.Close() }()
	var parsed struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	names := make([]string, 0, len(parsed.Models))
	installed := targetModel == ""
	for _, m := range parsed.Models {
		names = append(names, m.Name)
		if targetModel != "" && (m.Name == targetModel || strings.TrimSuffix(m.Name, ":latest") == targetModel) {
			installed = true
		}
	}
	msg := "本机 Ollama 可用"
	if targetModel != "" && !installed {
		msg = "本机 Ollama 已启动，但尚未拉取所选模型"
	}
	return map[string]any{
		"available":       resp.StatusCode == http.StatusOK,
		"model_installed": installed,
		"models":          names,
		"url":             cleaned,
		"message":         msg,
	}
}

// ProbeLocalOpenAI validates a loopback OpenAI-compatible URL and checks /models.
func ProbeLocalOpenAI(ctx context.Context, rawURL, targetModel, apiKey string) (map[string]any, error) {
	cleaned, err := ai.ValidateLocalOpenAIAddress(rawURL)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleaned+"/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return map[string]any{"available": false, "model_installed": false, "models": []string{}, "url": cleaned, "message": "未能连接本机 OpenAI 兼容服务"}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	names := make([]string, 0, len(parsed.Data))
	installed := targetModel == ""
	for _, m := range parsed.Data {
		names = append(names, m.ID)
		if m.ID == targetModel {
			installed = true
		}
	}
	return map[string]any{
		"available":       resp.StatusCode == http.StatusOK,
		"model_installed": installed,
		"models":          names,
		"url":             cleaned,
		"message":         "本机 OpenAI 兼容服务检查完成",
	}, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
