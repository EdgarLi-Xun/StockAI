package cloud

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"github.com/google/uuid"
)

const (
	SessionTTLSeconds           = 8 * 3600
	RememberedSessionTTLSeconds = 30 * 86400
)

var hhmmRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

// Actor represents an authenticated user session matching backend/cloud/auth.py Actor.
type Actor struct {
	ID          string
	Email       string
	Role        string
	Status      string
	VerifiedAt  string
	SessionHash string
}

// Public returns the client-safe user profile map.
func (a Actor) Public() map[string]any {
	return map[string]any{
		"id":       a.ID,
		"email":    a.Email,
		"role":     a.Role,
		"status":   a.Status,
		"verified": a.VerifiedAt != "",
	}
}

// Preferences stores per-user budget, fee, liquidity, and scheduling settings matching backend/cloud/preferences.py.
type Preferences struct {
	Budget                  float64     `json:"budget"`
	Fees                    engine.Fees `json:"fees"`
	MinDailyAmount          float64     `json:"min_daily_amount"`
	MaxRiskAgeHours         int         `json:"max_risk_age_hours"`
	MorningEnabled          bool        `json:"morning_enabled"`
	ClosingEnabled          bool        `json:"closing_enabled"`
	WeeklyEnabled           bool        `json:"weekly_enabled"`
	AutomaticAI             bool        `json:"automatic_ai"`
	TaskFailureEmailEnabled bool        `json:"task_failure_email_enabled"`
	ReportEmailEnabled      bool        `json:"report_email_enabled"`
	MorningTime             string      `json:"morning_time"`
	ClosingTime             string      `json:"closing_time"`
	WeeklyTime              string      `json:"weekly_time"`
}

// DefaultPreferences returns the default preferences matching backend/cloud/preferences.py Preferences().
func DefaultPreferences() Preferences {
	return Preferences{
		Budget:          1000,
		Fees:            engine.DefaultFees(),
		MinDailyAmount:  1000000,
		MaxRiskAgeHours: 24,
		MorningTime:     "08:00",
		ClosingTime:     "16:00",
		WeeklyTime:      "20:00",
	}
}

// Validate checks bounds and HH:MM clock strings matching Pydantic constraints.
func (p *Preferences) Validate() error {
	if math.IsNaN(p.Budget) || math.IsInf(p.Budget, 0) || p.Budget <= 0 || p.Budget > 1000 {
		return errors.New("单只预算须大于0且不超过1000元")
	}
	if math.IsNaN(p.MinDailyAmount) || math.IsInf(p.MinDailyAmount, 0) || p.MinDailyAmount < 0 || p.MinDailyAmount > 1e12 {
		return errors.New("最小日成交额无效")
	}
	if p.MaxRiskAgeHours < 1 || p.MaxRiskAgeHours > 72 {
		return errors.New("风险核验有效期须为1至72小时")
	}
	for _, t := range []string{p.MorningTime, p.ClosingTime, p.WeeklyTime} {
		if !hhmmRe.MatchString(t) {
			return errors.New("计划时间须为 HH:MM 格式")
		}
	}
	if p.Fees.StockCommission < 0 || p.Fees.StockCommission > 0.05 ||
		p.Fees.ETFCommission < 0 || p.Fees.ETFCommission > 0.05 ||
		p.Fees.StockMinimum < 0 || p.Fees.ETFMinimum < 0 ||
		p.Fees.StockStampSell < 0 || p.Fees.StockTransfer < 0 ||
		p.Fees.SlippageBps < 0 || p.Fees.SlippageBps > 500 {
		return errors.New("费率参数超出有效范围")
	}
	return nil
}

// GetPreferences loads and validates a user's preferences.
func GetPreferences(ctx context.Context, store *Store, uid string) (Preferences, error) {
	if uid == "" {
		return Preferences{}, errors.New("必须指定用户")
	}
	var raw string
	err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM user_settings WHERE user_id=?`, uid).Scan(&raw)
	if err != nil {
		return Preferences{}, errors.New("用户设置不存在")
	}
	p := DefaultPreferences()
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return Preferences{}, err
	}
	return p, nil
}

// SavePreferences validates and persists a user's preferences.
func SavePreferences(ctx context.Context, store *Store, uid string, rawMap map[string]any) (Preferences, error) {
	allowed := map[string]bool{
		"budget": true, "fees": true, "min_daily_amount": true, "max_risk_age_hours": true,
		"morning_enabled": true, "closing_enabled": true, "weekly_enabled": true,
		"automatic_ai": true, "task_failure_email_enabled": true, "report_email_enabled": true,
		"morning_time": true, "closing_time": true, "weekly_time": true,
	}
	for k := range rawMap {
		if !allowed[k] {
			return Preferences{}, errors.New("偏好设置包含不允许的字段")
		}
	}
	p := DefaultPreferences()
	encoded, err := json.Marshal(rawMap)
	if err != nil {
		return Preferences{}, err
	}
	if err := json.Unmarshal(encoded, &p); err != nil {
		return Preferences{}, errors.New("偏好设置格式无效")
	}
	if err := p.Validate(); err != nil {
		return Preferences{}, err
	}
	outBytes, err := json.Marshal(p)
	if err != nil {
		return Preferences{}, err
	}
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return errors.New("账号不可用")
		}
		_, err := tx.ExecContext(ctx, `UPDATE user_settings SET payload_json=? WHERE user_id=?`, string(outBytes), uid)
		return err
	})
	return p, err
}

// Auth manages registration, invitation codes, Argon2id credentials, sessions, CSRF, rate limits, and reauth grants.
type Auth struct {
	Store     *Store
	Keys      *core.Keyring
	dummyHash string
}

// NewAuth initializes an Auth service with a constant-time dummy Argon2id hash.
func NewAuth(store *Store, keys *core.Keyring) *Auth {
	dummy, _ := core.Argon2Hash("StockAI-Dummy-Timing-Guard-2026!")
	return &Auth{Store: store, Keys: keys, dummyHash: dummy}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomURLToken(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// SessionLifetime validates remember (must be bool when provided) and returns TTL seconds.
func SessionLifetime(remember bool) int {
	if remember {
		return RememberedSessionTTLSeconds
	}
	return SessionTTLSeconds
}

// Limit enforces a fixed-window SQLite rate limit matching backend/cloud/auth.py Auth.limit().
func (a *Auth) Limit(ctx context.Context, purpose, identity string, maximum int, seconds int) error {
	key := sha256Hex(purpose + ":" + identity)
	nowSec := float64(time.Now().UnixNano()) / 1e9
	return a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var windowStart float64
		var hits int
		err := tx.QueryRowContext(ctx, `SELECT window_start,hits FROM rate_limits WHERE key=?`, key).Scan(&windowStart, &hits)
		if errors.Is(err, sql.ErrNoRows) || nowSec-windowStart >= float64(seconds) {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO rate_limits(key,window_start,hits) VALUES(?,?,1)
				 ON CONFLICT(key) DO UPDATE SET window_start=excluded.window_start,hits=1`,
				key, nowSec,
			)
			return err
		}
		if err != nil {
			return err
		}
		if hits >= maximum {
			return NewAuthError("RATE_LIMIT", "请求过于频繁，请稍后再试", 429)
		}
		_, err = tx.ExecContext(ctx, `UPDATE rate_limits SET hits=hits+1 WHERE key=?`, key)
		return err
	})
}

// NewUserTx creates a user + default user_settings inside an existing transaction.
func (a *Auth) NewUserTx(ctx context.Context, tx *sql.Tx, email, password, role string, verified bool) (string, error) {
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return "", NewAuthError("INVALID_EMAIL", "请输入有效邮箱", 400)
	}
	hash, err := core.Argon2Hash(password)
	if err != nil {
		return "", NewAuthError("WEAK_PASSWORD", "密码须为12至200个字符", 400)
	}
	uid := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.StampUTC(time.Time{})
	status := "pending"
	var verifiedAt any
	if verified {
		status = "active"
		verifiedAt = ts
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO users(id,email,password_hash,role,status,verified_at,created_at) VALUES(?,?,?,?,?,?,?)`,
		uid, normEmail, hash, role, status, verifiedAt, ts,
	); err != nil {
		return "", err
	}
	defPrefs, _ := json.Marshal(DefaultPreferences())
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO user_settings(user_id,payload_json,default_profile_id) VALUES(?,?,NULL)`,
		uid, string(defPrefs),
	); err != nil {
		return "", err
	}
	return uid, nil
}

// CreateAdmin creates the initial verified administrator account if none exists.
func (a *Auth) CreateAdmin(ctx context.Context, email, password string) (string, error) {
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return "", NewAuthError("INVALID_EMAIL", "请输入有效邮箱", 400)
	}
	hash, err := core.Argon2Hash(password)
	if err != nil {
		return "", NewAuthError("WEAK_PASSWORD", "密码须为12至200个字符", 400)
	}
	var uid string
	err = a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE role='admin' LIMIT 1`).Scan(&existing); err == nil {
			return NewAuthError("ALREADY_INITIALIZED", "已存在管理员，不自动覆盖身份", 400)
		}
		uid = strings.ReplaceAll(uuid.NewString(), "-", "")
		ts := core.StampUTC(time.Time{})
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users(id,email,password_hash,role,status,verified_at,created_at) VALUES(?,?,?,?,?,?,?)`,
			uid, normEmail, hash, "admin", "active", ts, ts,
		); err != nil {
			return err
		}
		defPrefs, _ := json.Marshal(DefaultPreferences())
		_, err := tx.ExecContext(ctx,
			`INSERT INTO user_settings(user_id,payload_json,default_profile_id) VALUES(?,?,NULL)`,
			uid, string(defPrefs),
		)
		return err
	})
	return uid, err
}

// CreateInvitation generates a one-time invitation code valid for 7 days.
func (a *Auth) CreateInvitation(ctx context.Context, adminID string) (map[string]any, error) {
	code := randomURLToken(24)
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.StampUTC(time.Time{})
	exp := laterUTC(7 * 86400)
	if err := a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO invitations(id,code_hash,created_by,created_at,expires_at) VALUES(?,?,?,?,?)`,
			ident, sha256Hex(code), adminID, ts, exp,
		)
		return err
	}); err != nil {
		return nil, err
	}
	_ = a.Store.Audit(ctx, adminID, "invitation_create", ident)
	return map[string]any{"id": ident, "code": code, "expires_at": exp}, nil
}

func (a *Auth) queueMailTokenTx(ctx context.Context, tx *sql.Tx, uid, purpose string) error {
	ts := core.StampUTC(time.Time{})
	token := randomURLToken(40)
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	ttl := 1800
	if purpose == "verify" {
		ttl = 86400
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_tokens SET consumed_at=? WHERE user_id=? AND purpose=? AND consumed_at IS NULL`, ts, uid, purpose); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='cancelled',payload_json=NULL WHERE user_id=? AND purpose=? AND state!='sent'`, uid, purpose); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_tokens(id,user_id,purpose,token_hash,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,NULL,?)`,
		ident, uid, purpose, sha256Hex(token), laterUTC(ttl), ts); err != nil {
		return err
	}
	outID := strings.ReplaceAll(uuid.NewString(), "-", "")
	return QueueAuthMail(ctx, a.Keys, tx, outID, a.Store.SiteID, uid, purpose, token, ttl)
}

// Register atomically consumes an invitation code, creates a pending user, and queues a verification email.
func (a *Auth) Register(ctx context.Context, email, password, code, peer string) (map[string]any, error) {
	if err := a.Limit(ctx, "register-ip", peer, 12, 3600); err != nil {
		return nil, err
	}
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return nil, NewAuthError("INVALID_EMAIL", "请输入有效邮箱", 400)
	}
	hash, err := core.Argon2Hash(password)
	if err != nil {
		return nil, NewAuthError("WEAK_PASSWORD", "密码须为12至200个字符", 400)
	}
	err = a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		nowTS := core.StampUTC(time.Time{})
		var invID, exp string
		var revoked, usedBy sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT id,expires_at,revoked_at,used_by FROM invitations WHERE code_hash=?`, sha256Hex(code)).Scan(&invID, &exp, &revoked, &usedBy)
		if err != nil || revoked.Valid || usedBy.Valid || exp <= nowTS {
			return NewAuthError("INVALID_INVITATION", "邀请码无效、过期、已撤销或已使用", 400)
		}
		var dup string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE email=?`, normEmail).Scan(&dup); err == nil {
			return NewAuthError("REGISTRATION_UNAVAILABLE", "无法完成注册，请检查输入或使用找回密码", 400)
		}
		uid := strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users(id,email,password_hash,role,status,created_at) VALUES(?,?,?,'user','pending',?)`,
			uid, normEmail, hash, nowTS,
		); err != nil {
			return err
		}
		defPrefs, _ := json.Marshal(DefaultPreferences())
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_settings(user_id,payload_json,default_profile_id) VALUES(?,?,NULL)`, uid, string(defPrefs)); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE invitations SET used_by=?,used_at=? WHERE id=? AND used_by IS NULL AND revoked_at IS NULL AND expires_at>?`,
			uid, nowTS, invID, nowTS,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return NewAuthError("INVALID_INVITATION", "邀请码已被使用", 400)
		}
		return a.queueMailTokenTx(ctx, tx, uid, "verify")
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accepted": true,
		"message":  "注册已提交，请检查邮箱完成验证；如未收到，可重发验证邮件。",
	}, nil
}

// Resend rate-limits and queues a new verification or password reset email without leaking account existence.
func (a *Auth) Resend(ctx context.Context, email, peer, purpose string) (map[string]any, error) {
	if err := a.Limit(ctx, "mail-ip", peer, 10, 3600); err != nil {
		return nil, err
	}
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return nil, NewAuthError("INVALID_EMAIL", "请输入有效邮箱", 400)
	}
	if err := a.Limit(ctx, "mail-email", normEmail, 3, 900); err != nil {
		return nil, err
	}
	err = a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var uid, status string
		var verified sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT id,status,verified_at FROM users WHERE email=?`, normEmail).Scan(&uid, &status, &verified)
		if err != nil {
			return nil
		}
		eligible := status != "disabled" && (purpose == "reset" || !verified.Valid)
		if eligible {
			return a.queueMailTokenTx(ctx, tx, uid, purpose)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"accepted": true, "message": "如账号符合条件，邮件将发送至对应邮箱。"}, nil
}

// Consume atomically validates and consumes a verify or reset token.
func (a *Auth) Consume(ctx context.Context, token, purpose, newPassword string) (map[string]any, error) {
	var encoded string
	if purpose == "reset" {
		var err error
		encoded, err = core.Argon2Hash(newPassword)
		if err != nil {
			return nil, NewAuthError("WEAK_PASSWORD", "密码须为12至200个字符", 400)
		}
	}
	err := a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		nowTS := core.StampUTC(time.Time{})
		var tokID, uid, exp, userStatus string
		var consumed sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT t.id,t.user_id,t.expires_at,t.consumed_at,u.status
			 FROM auth_tokens t JOIN users u ON u.id=t.user_id
			 WHERE t.token_hash=? AND t.purpose=?`,
			sha256Hex(token), purpose,
		).Scan(&tokID, &uid, &exp, &consumed, &userStatus)
		if err != nil || consumed.Valid || exp <= nowTS || userStatus == "disabled" {
			return NewAuthError("INVALID_TOKEN", "链接无效、已使用或已过期", 400)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE auth_tokens SET consumed_at=? WHERE id=? AND consumed_at IS NULL`, nowTS, tokID); err != nil {
			return err
		}
		if purpose == "verify" {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET verified_at=?,status='active' WHERE id=?`, nowTS, uid); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, encoded, uid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE user_id=?`, nowTS, uid); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE mail_outbox SET payload_json=NULL,state='cancelled' WHERE user_id=? AND purpose=? AND state!='sent'`, uid, purpose)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// Login verifies credentials with timing-safe Argon2id, enforces rate limits, and issues session + CSRF tokens.
func (a *Auth) Login(ctx context.Context, email, password, peer string, remember bool) (token, csrf string, actor Actor, err error) {
	ttl := SessionLifetime(remember)
	if err := a.Limit(ctx, "login-ip", peer, 20, 300); err != nil {
		return "", "", Actor{}, err
	}
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return "", "", Actor{}, NewAuthError("INVALID_EMAIL", "请输入有效邮箱", 400)
	}
	if err := a.Limit(ctx, "login-email", normEmail, 10, 300); err != nil {
		return "", "", Actor{}, err
	}
	if len([]rune(password)) < 12 || len([]rune(password)) > 200 {
		return "", "", Actor{}, NewAuthError("INVALID_LOGIN", "邮箱、密码或账号状态不正确", 401)
	}

	var uid, pwHash, status string
	rowErr := a.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT id,password_hash,status FROM users WHERE email=?`, normEmail).Scan(&uid, &pwHash, &status)
	hashToCheck := a.dummyHash
	if rowErr == nil {
		hashToCheck = pwHash
	}
	valid := core.Argon2Verify(hashToCheck, password)
	if rowErr != nil || !valid || status == "disabled" {
		return "", "", Actor{}, NewAuthError("INVALID_LOGIN", "邮箱、密码或账号状态不正确", 401)
	}

	token = randomURLToken(48)
	csrf = randomURLToken(32)
	ul := a.Store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err = a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var checkID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=? AND status!='disabled' AND password_hash=?`, uid, pwHash).Scan(&checkID); err != nil {
			return NewAuthError("INVALID_LOGIN", "账号状态已改变，请重新登录", 401)
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at,revoked_at,created_at) VALUES(?,?,?,?,NULL,?)`,
			sha256Hex(token), uid, sha256Hex(csrf), laterUTC(ttl), core.StampUTC(time.Time{}),
		)
		return err
	})
	if err != nil {
		return "", "", Actor{}, err
	}
	actor, err = a.ActorFromToken(ctx, token)
	return token, csrf, actor, err
}

// ActorFromToken resolves a session token into an authenticated Actor.
func (a *Auth) ActorFromToken(ctx context.Context, token string) (Actor, error) {
	if token == "" {
		return Actor{}, NewAuthError("LOGIN_REQUIRED", "请先登录", 401)
	}
	var act Actor
	var verified sql.NullString
	err := a.Store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT u.id,u.email,u.role,u.status,u.verified_at,s.token_hash
		 FROM sessions s JOIN users u ON u.id=s.user_id
		 WHERE s.token_hash=? AND s.revoked_at IS NULL AND s.expires_at>? AND u.status!='disabled'`,
		sha256Hex(token), core.StampUTC(time.Time{}),
	).Scan(&act.ID, &act.Email, &act.Role, &act.Status, &verified, &act.SessionHash)
	if err != nil {
		return Actor{}, NewAuthError("LOGIN_REQUIRED", "登录已失效，请重新登录", 401)
	}
	act.VerifiedAt = verified.String
	return act, nil
}

// RotateCSRF generates a fresh CSRF token and binds it to the current session if active.
func (a *Auth) RotateCSRF(ctx context.Context, sessionToken string) (string, error) {
	val := randomURLToken(32)
	if sessionToken != "" {
		err := a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET csrf_hash=? WHERE token_hash=? AND revoked_at IS NULL`, sha256Hex(val), sha256Hex(sessionToken))
			return err
		})
		if err != nil {
			return "", err
		}
	}
	return val, nil
}

// Reauth verifies password and creates a 5-minute single-use grant bound to session + resource.
func (a *Auth) Reauth(ctx context.Context, act Actor, password, resource, purpose string) (string, error) {
	if purpose == "" {
		purpose = "backup_export"
	}
	if err := a.Limit(ctx, "reauth", act.ID, 6, 300); err != nil {
		return "", err
	}
	var pwHash string
	err := a.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id=? AND status='active'`, act.ID).Scan(&pwHash)
	if err != nil || !core.Argon2Verify(pwHash, password) {
		return "", NewAuthError("REAUTH_FAILED", "密码验证未通过", 401)
	}
	token := randomURLToken(40)
	err = a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO reauth_grants(token_hash,user_id,session_hash,purpose,resource_id,expires_at,consumed_at) VALUES(?,?,?,?,?,?,NULL)`,
			sha256Hex(token), act.ID, act.SessionHash, purpose, resource, laterUTC(300),
		)
		return err
	})
	return token, err
}

// ConsumeGrant atomically consumes a single-use backup export reauth grant.
func (a *Auth) ConsumeGrant(ctx context.Context, act Actor, token, resource string) error {
	return a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		nowTS := core.StampUTC(time.Time{})
		res, err := tx.ExecContext(ctx,
			`UPDATE reauth_grants SET consumed_at=? WHERE token_hash=? AND user_id=? AND session_hash=? AND purpose='backup_export' AND resource_id=? AND expires_at>? AND consumed_at IS NULL`,
			nowTS, sha256Hex(token), act.ID, act.SessionHash, resource, nowTS,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return NewAuthError("REAUTH_REQUIRED", "请再次验证管理员密码后导出", 403)
		}
		return nil
	})
}

// SetUserDisabled toggles a user's disabled state, revoking sessions and cancelling active jobs when disabling.
func (a *Auth) SetUserDisabled(ctx context.Context, adminActor Actor, targetID string, disabled bool) error {
	if targetID == adminActor.ID {
		return NewAuthError("SELF_DISABLE", "不能在此停用当前管理员", 400)
	}
	ul := a.Store.Pool.UserLock(targetID)
	ul.Lock()
	defer ul.Unlock()
	err := a.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=?`, targetID).Scan(&exists); err != nil {
			return NewAuthError("NOT_FOUND", "记录不存在", 404)
		}
		disInt := 0
		if disabled {
			disInt = 1
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET status=CASE WHEN ? THEN 'disabled' WHEN verified_at IS NULL THEN 'pending' ELSE 'active' END WHERE id=?`,
			disInt, targetID,
		); err != nil {
			return err
		}
		if disabled {
			nowTS := core.StampUTC(time.Time{})
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE user_id=?`, nowTS, targetID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE personal_jobs SET status='cancelled',error_code='ACCOUNT_DISABLED',finished_at=? WHERE user_id=? AND status IN ('queued','running')`, nowTS, targetID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	action := "user_enable"
	if disabled {
		action = "user_disable"
	}
	_ = a.Store.Audit(ctx, adminActor.ID, action, targetID)
	return nil
}

// EraseAccount verifies confirmation phrase & password, records irreversible erasure in ErasureJournal, and purges data.
func (a *Auth) EraseAccount(ctx context.Context, journal *ErasureJournal, act Actor, password, confirmation string) (map[string]any, error) {
	if confirmation != "注销并删除我的全部个人数据" {
		return nil, NewAuthError("CONFIRMATION_REQUIRED", "请准确输入注销确认语句", 400)
	}
	var pwHash string
	if err := a.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id=?`, act.ID).Scan(&pwHash); err != nil || !core.Argon2Verify(pwHash, password) {
		return nil, NewAuthError("REAUTH_FAILED", "密码验证未通过", 401)
	}
	a.Store.PublishMu.Lock()
	ul := a.Store.Pool.UserLock(act.ID)
	ul.Lock()
	err := journal.Append(act.ID)
	if err == nil {
		err = PurgeUser(ctx, a.Store, act.ID)
	}
	ul.Unlock()
	a.Store.PublishMu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"erased":         true,
		"remote_cleanup": nil,
		"message":        "个人数据及可用模型凭据已删除。历史加密备份最多保留30天；恢复时将先执行独立注销记录。",
	}, nil
}

func fmtFloat(v float64) string {
	return fmt.Sprintf("%.4f", v)
}
