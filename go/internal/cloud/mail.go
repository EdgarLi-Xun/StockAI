package cloud

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

const (
	smtpSettingsKey = "smtp_settings"
	smtpSecretKey   = "smtp_secret"
	smtpSiteBind    = "site"
	smtpResource    = "smtp"
	smtpPurpose     = "smtp-password"

	MailPurposeTaskFailure = "task_failure"
	MailPurposeReport      = "report"
)

var (
	smtpHostRe  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,198}[A-Za-z0-9])?$`)
	smtpEmailRe = regexp.MustCompile(`^[^@\s]{1,64}@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)
)

// SMTPPreset describes a built-in email provider template matching backend/cloud/smtp_settings.py.
type SMTPPreset struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	StartTLS bool   `json:"starttls"`
	Note     string `json:"note"`
}

// SMTPPresets lists supported preset providers.
var SMTPPresets = []SMTPPreset{
	{ID: "qq", Label: "QQ 邮箱", Host: "smtp.qq.com", Port: 465, StartTLS: false, Note: "登录账号填完整 QQ 邮箱。授权码在 QQ 邮箱的设置里生成，不是 QQ 密码。"},
	{ID: "163", Label: "网易 163", Host: "smtp.163.com", Port: 465, StartTLS: false, Note: "登录账号填完整 163 邮箱。密码使用客户端授权码。"},
	{ID: "126", Label: "126 邮箱", Host: "smtp.126.com", Port: 465, StartTLS: false, Note: "登录账号填完整 126 邮箱。密码使用客户端授权码。"},
	{ID: "gmail", Label: "Gmail", Host: "smtp.gmail.com", Port: 465, StartTLS: false, Note: "使用 Gmail 地址和应用专用密码。"},
	{ID: "outlook", Label: "Outlook", Host: "smtp.office365.com", Port: 587, StartTLS: true, Note: "使用 Outlook 邮箱。加密方式为 STARTTLS。"},
	{ID: "custom", Label: "自定义", Host: "", Port: 465, StartTLS: false, Note: "按邮件服务商提供的 SMTP 服务器、端口和加密方式填写。"},
}

var reportLabels = map[string]string{
	"standard":   "标准版早报",
	"closing":    "收盘跟踪",
	"full":       "周度复盘",
	"supplement": "报告补充 AI",
}

// MailAccount holds effective SMTP credentials used for transmission (never returned by HTTP APIs).
type MailAccount struct {
	Host     string
	Port     int
	Username string
	Password string
	Sender   string
	StartTLS bool
}

// MailMessage represents a single outgoing plain-text UTF-8 email.
type MailMessage struct {
	From    string
	To      string
	Subject string
	Body    string
}

// SMTPResponseError carries one or more SMTP status codes (4xx retryable vs 5xx permanent reject).
type SMTPResponseError struct {
	Codes []int
	Err   error
}

func (e *SMTPResponseError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("smtp error codes %v", e.Codes)
}

var errTaskMailCancelled = errors.New("task mail cancelled")

type savedSMTPSettings struct {
	Provider     string `json:"provider"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	StartTLS     bool   `json:"starttls"`
	Username     string `json:"username"`
	Sender       string `json:"sender"`
	Enabled      bool   `json:"enabled"`
	PasswordHint string `json:"password_hint"`
}

func loadSavedSMTP(ctx context.Context, store *Store) *savedSMTPSettings {
	var raw string
	if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key=?`, smtpSettingsKey).Scan(&raw); err != nil {
		return nil
	}
	var out savedSMTPSettings
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return &out
}

func smtpSecretPresent(ctx context.Context, store *Store) bool {
	var one int
	return store.Pool.ReadDB.QueryRowContext(ctx, `SELECT 1 FROM cloud_meta WHERE key=?`, smtpSecretKey).Scan(&one) == nil
}

// SMTPConfigured reports whether saved SMTP settings or fallback env SMTP settings are complete.
func SMTPConfigured(ctx context.Context, store *Store) bool {
	if row := loadSavedSMTP(ctx, store); row != nil {
		return row.Enabled && row.Host != "" && row.Sender != "" && row.Username != "" && smtpSecretPresent(ctx, store)
	}
	return store.Cfg.SMTPHost != "" && store.Cfg.SMTPFrom != ""
}

// EffectiveMailAccount resolves the active SMTP account (saved settings do NOT fall back to env if disabled).
func EffectiveMailAccount(ctx context.Context, store *Store, keys *core.Keyring) *MailAccount {
	if row := loadSavedSMTP(ctx, store); row != nil {
		if keys == nil || !row.Enabled || row.Host == "" || row.Sender == "" || row.Username == "" {
			return nil
		}
		var env string
		if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key=?`, smtpSecretKey).Scan(&env); err != nil {
			return nil
		}
		pw, err := keys.Open(env, store.SiteID, smtpSiteBind, smtpResource, smtpPurpose)
		if err != nil || pw == "" {
			return nil
		}
		return &MailAccount{
			Host:     row.Host,
			Port:     row.Port,
			Username: row.Username,
			Password: pw,
			Sender:   row.Sender,
			StartTLS: row.StartTLS,
		}
	}
	if store.Cfg.SMTPHost == "" || store.Cfg.SMTPFrom == "" {
		return nil
	}
	port := store.Cfg.SMTPPort
	if port <= 0 {
		port = 465
	}
	return &MailAccount{
		Host:     store.Cfg.SMTPHost,
		Port:     port,
		Username: store.Cfg.SMTPUser,
		Password: store.Cfg.SMTPPassword,
		Sender:   store.Cfg.SMTPFrom,
		StartTLS: store.Cfg.SMTPStartTLS,
	}
}

// ViewSMTPSettings returns the admin-safe SMTP view without exposing passwords.
func ViewSMTPSettings(ctx context.Context, store *Store) map[string]any {
	row := loadSavedSMTP(ctx, store)
	envConfigured := store.Cfg.SMTPHost != "" && store.Cfg.SMTPFrom != ""
	if row == nil {
		port := store.Cfg.SMTPPort
		if port <= 0 {
			port = 465
		}
		source := "none"
		if envConfigured {
			source = "environment"
		}
		return map[string]any{
			"provider":      "custom",
			"host":          store.Cfg.SMTPHost,
			"port":          port,
			"starttls":      store.Cfg.SMTPStartTLS,
			"username":      store.Cfg.SMTPUser,
			"sender":        store.Cfg.SMTPFrom,
			"enabled":       envConfigured,
			"password_hint": "",
			"password_set":  store.Cfg.SMTPPassword != "",
			"saved":         false,
			"source":        source,
			"configured":    SMTPConfigured(ctx, store),
			"providers":     SMTPPresets,
		}
	}
	return map[string]any{
		"provider":      row.Provider,
		"host":          row.Host,
		"port":          row.Port,
		"starttls":      row.StartTLS,
		"username":      row.Username,
		"sender":        row.Sender,
		"enabled":       row.Enabled,
		"password_hint": row.PasswordHint,
		"password_set":  smtpSecretPresent(ctx, store),
		"saved":         true,
		"source":        "saved",
		"configured":    SMTPConfigured(ctx, store),
		"providers":     SMTPPresets,
	}
}

// SaveSMTPSettings validates and persists SMTP settings, encrypting password in cloud_meta.
func SaveSMTPSettings(ctx context.Context, store *Store, keys *core.Keyring, actor string, payload map[string]any) (map[string]any, error) {
	allowed := map[string]bool{
		"provider": true, "enabled": true, "host": true, "port": true,
		"starttls": true, "username": true, "sender": true, "password": true,
	}
	for k := range payload {
		if !allowed[k] {
			return nil, errors.New("邮件配置不合法")
		}
	}
	provider, _ := payload["provider"].(string)
	var preset *SMTPPreset
	for i := range SMTPPresets {
		if SMTPPresets[i].ID == provider {
			preset = &SMTPPresets[i]
			break
		}
	}
	if preset == nil {
		return nil, errors.New("不支持的邮箱服务商")
	}
	enabled, okEn := payload["enabled"].(bool)
	if !okEn {
		return nil, errors.New("邮件配置不合法")
	}

	host := preset.Host
	if rawHost, ok := payload["host"].(string); ok && strings.TrimSpace(rawHost) != "" {
		host = strings.TrimSpace(rawHost)
	}
	port := preset.Port
	if rawPort, exists := payload["port"]; exists {
		p, ok := parseIntAny(rawPort)
		if !ok || p < 1 || p > 65535 {
			return nil, errors.New("邮件配置不合法")
		}
		port = p
	}
	starttls := preset.StartTLS
	if rawTLS, exists := payload["starttls"]; exists {
		b, ok := rawTLS.(bool)
		if !ok {
			return nil, errors.New("邮件配置不合法")
		}
		starttls = b
	}
	username, _ := payload["username"].(string)
	sender, _ := payload["sender"].(string)
	username = strings.TrimSpace(username)
	sender = strings.TrimSpace(sender)

	validateHost := func(h string) error {
		if !smtpHostRe.MatchString(h) || strings.Contains(h, "..") {
			return errors.New("SMTP 服务器无效")
		}
		return nil
	}
	validateEmail := func(v, label string) error {
		if len(v) > 200 || !smtpEmailRe.MatchString(v) {
			return errors.New(label + "无效")
		}
		return nil
	}
	if enabled {
		if host == "" {
			return nil, errors.New("请填写 SMTP 服务器")
		}
		if err := validateHost(host); err != nil {
			return nil, err
		}
		if err := validateEmail(username, "发信账号"); err != nil {
			return nil, err
		}
		if err := validateEmail(sender, "发件人"); err != nil {
			return nil, err
		}
	} else if host != "" {
		if err := validateHost(host); err != nil {
			return nil, err
		}
		if username != "" {
			if err := validateEmail(username, "发信账号"); err != nil {
				return nil, err
			}
		}
		if sender != "" {
			if err := validateEmail(sender, "发件人"); err != nil {
				return nil, err
			}
		}
	}

	password, _ := payload["password"].(string)
	if len(password) > 200 || strings.ContainsAny(password, "\r\n") || (password != "" && strings.TrimSpace(password) == "") {
		return nil, errors.New("授权码或密码无效")
	}

	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var existing *savedSMTPSettings
		var rawCur string
		if err := tx.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key=?`, smtpSettingsKey).Scan(&rawCur); err == nil {
			var parsed savedSMTPSettings
			if json.Unmarshal([]byte(rawCur), &parsed) == nil {
				existing = &parsed
			}
		}
		var one int
		hasSecret := tx.QueryRowContext(ctx, `SELECT 1 FROM cloud_meta WHERE key=?`, smtpSecretKey).Scan(&one) == nil
		if enabled && password == "" && !hasSecret {
			return errors.New("请填写授权码或密码")
		}
		hint := ""
		if len(password) >= 4 {
			hint = password[len(password)-4:]
		} else if password == "" && existing != nil {
			hint = existing.PasswordHint
		}
		pub := savedSMTPSettings{
			Provider:     provider,
			Host:         host,
			Port:         port,
			StartTLS:     starttls,
			Username:     username,
			Sender:       sender,
			Enabled:      enabled,
			PasswordHint: hint,
		}
		pubRaw, err := core.CanonicalJSON(pub)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO cloud_meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, smtpSettingsKey, string(pubRaw)); err != nil {
			return err
		}
		if password != "" {
			sealed, err := keys.Seal(password, store.SiteID, smtpSiteBind, smtpResource, smtpPurpose)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO cloud_meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, smtpSecretKey, sealed); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	_ = store.Audit(ctx, actor, "save_mail_settings", provider)
	return ViewSMTPSettings(ctx, store), nil
}

// TransmitSMTP sends one message via implicit TLS (SMTPS) or STARTTLS with strict TLS server verification.
func TransmitSMTP(account MailAccount, msg MailMessage, beforeSend func() error) error {
	addr := net.JoinHostPort(account.Host, fmt.Sprintf("%d", account.Port))
	tlsCfg := &tls.Config{
		ServerName: account.Host,
		MinVersion: tls.VersionTLS12,
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}

	var client *smtp.Client
	if account.StartTLS {
		conn, err := dialer.Dial("tcp", addr)
		if err != nil {
			return err
		}
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		c, err := smtp.NewClient(conn, account.Host)
		if err != nil {
			_ = conn.Close()
			return wrapSMTPError(err)
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			_ = c.Close()
			return wrapSMTPError(err)
		}
		client = c
	} else {
		conn, err := tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
		if err != nil {
			return err
		}
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		c, err := smtp.NewClient(conn, account.Host)
		if err != nil {
			_ = conn.Close()
			return wrapSMTPError(err)
		}
		client = c
	}
	defer func() { _ = client.Close() }()

	if account.Username != "" {
		auth := smtp.PlainAuth("", account.Username, account.Password, account.Host)
		if err := client.Auth(auth); err != nil {
			return wrapSMTPError(err)
		}
	}
	if beforeSend != nil {
		if err := beforeSend(); err != nil {
			return err
		}
	}
	if err := client.Mail(msg.From); err != nil {
		return wrapSMTPError(err)
	}
	if err := client.Rcpt(msg.To); err != nil {
		return wrapSMTPError(err)
	}
	wc, err := client.Data()
	if err != nil {
		return wrapSMTPError(err)
	}
	raw := formatUTF8Email(msg)
	if _, err := wc.Write(raw); err != nil {
		_ = wc.Close()
		return wrapSMTPError(err)
	}
	if err := wc.Close(); err != nil {
		return wrapSMTPError(err)
	}
	_ = client.Quit()
	return nil
}

func wrapSMTPError(err error) error {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return &SMTPResponseError{Codes: []int{tpErr.Code}, Err: err}
	}
	return err
}

func formatUTF8Email(msg MailMessage) []byte {
	encodedSubj := "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(msg.Subject)) + "?="
	body := msg.Body
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	var b strings.Builder
	b.WriteString("From: " + msg.From + "\r\n")
	b.WriteString("To: " + msg.To + "\r\n")
	b.WriteString("Subject: " + encodedSubj + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	b64 := base64.StdEncoding.EncodeToString([]byte(body))
	for i := 0; i < len(b64); i += 76 {
		end := i + 76
		if end > len(b64) {
			end = len(b64)
		}
		b.WriteString(b64[i:end] + "\r\n")
	}
	return []byte(b.String())
}

func laterUTC(seconds int) string {
	return core.StampUTC(time.Now().UTC().Add(time.Duration(seconds) * time.Second))
}

func userMailPrefEnabled(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, uid, jsonField string) bool {
	var enabled sql.NullInt64
	err := q.QueryRowContext(ctx,
		`SELECT json_extract(s.payload_json,?) FROM user_settings s JOIN users u ON u.id=s.user_id
		 WHERE s.user_id=? AND u.status='active' AND u.verified_at IS NOT NULL`,
		"$."+jsonField, uid,
	).Scan(&enabled)
	return err == nil && enabled.Valid && enabled.Int64 != 0
}

// QueueTaskFailure enqueues an encrypted task failure email if user preference and SMTP are enabled.
func QueueTaskFailure(ctx context.Context, store *Store, keys *core.Keyring, tx *sql.Tx, uid, jobID, notice, ts string) error {
	if keys == nil || !userMailPrefEnabled(ctx, tx, uid, "task_failure_email_enabled") || !SMTPConfigured(ctx, store) {
		return nil
	}
	ident := "task-failure:" + jobID
	var siteID string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='site_id'`).Scan(&siteID); err != nil {
		return err
	}
	rawPayload, err := core.CanonicalJSON(map[string]any{"notice": notice})
	if err != nil {
		return err
	}
	sealed, err := keys.Seal(string(rawPayload), siteID, uid, ident, "mail")
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO mail_outbox(id,user_id,purpose,payload_json,state,next_at,expires_at,created_at)
		 VALUES(?,?,?,?,'queued',?,?,?) ON CONFLICT(id) DO NOTHING`,
		ident, uid, MailPurposeTaskFailure, sealed, ts, laterUTC(86400), ts,
	)
	return err
}

// QueueReport enqueues an encrypted report email referencing an archived report_id.
func QueueReport(ctx context.Context, store *Store, keys *core.Keyring, tx *sql.Tx, uid, reportID, ts string) error {
	if keys == nil || reportID == "" || !userMailPrefEnabled(ctx, tx, uid, "report_email_enabled") || !SMTPConfigured(ctx, store) {
		return nil
	}
	ident := "report:" + reportID
	var siteID string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='site_id'`).Scan(&siteID); err != nil {
		return err
	}
	rawPayload, err := core.CanonicalJSON(map[string]any{"report_id": reportID})
	if err != nil {
		return err
	}
	sealed, err := keys.Seal(string(rawPayload), siteID, uid, ident, "mail")
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO mail_outbox(id,user_id,purpose,payload_json,state,next_at,expires_at,created_at)
		 VALUES(?,?,?,?,'queued',?,?,?) ON CONFLICT(id) DO NOTHING`,
		ident, uid, MailPurposeReport, sealed, ts, laterUTC(86400), ts,
	)
	return err
}

// QueueAuthMail enqueues an encrypted email-verification or password-reset email.
func QueueAuthMail(ctx context.Context, keys *core.Keyring, tx *sql.Tx, id, siteID, uid, authPurpose, token string, ttlSec int) error {
	rawPayload, err := core.CanonicalJSON(map[string]any{"purpose": authPurpose, "token": token})
	if err != nil {
		return err
	}
	sealed, err := keys.Seal(string(rawPayload), siteID, uid, id, "mail")
	if err != nil {
		return err
	}
	ts := core.StampUTC(time.Time{})
	_, err = tx.ExecContext(ctx,
		`INSERT INTO mail_outbox(id,user_id,purpose,payload_json,state,next_at,expires_at,created_at)
		 VALUES(?,?,?,?,'queued',?,?,?)`,
		id, uid, authPurpose, sealed, ts, laterUTC(ttlSec), ts,
	)
	return err
}

type outboxRow struct {
	id, userID, purpose, payload, state, expiresAt, email, userStatus string
	attempts                                                          int
}

// SendOne claims and processes one due mail_outbox row, matching backend/cloud/mail.py send_one().
// Returns (true, nil) if a row was processed (sent, cancelled, expired, retried, or failed),
// or (false, nil) if maintenance is active, queue is empty, or SMTP is not configured.
func SendOne(ctx context.Context, store *Store, keys *core.Keyring, customSender func(msg MailMessage) error) (bool, error) {
	var account *MailAccount
	if customSender == nil {
		account = EffectiveMailAccount(ctx, store, keys)
	}

	var claimed *outboxRow
	earlyDone := false
	earlyProcessed := false
	nowTS := core.StampUTC(time.Time{})

	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var maint string
		if err := tx.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='maintenance'`).Scan(&maint); err != nil || maint != "0" {
			earlyDone = true
			return nil
		}
		var r outboxRow
		var payload sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT m.id,m.user_id,m.purpose,m.payload_json,m.state,m.attempts,m.expires_at,u.email,u.status
			 FROM mail_outbox m JOIN users u ON u.id=m.user_id
			 WHERE m.state IN ('queued','retry') AND m.next_at<=?
			 ORDER BY m.created_at LIMIT 1`, nowTS,
		).Scan(&r.id, &r.userID, &r.purpose, &payload, &r.state, &r.attempts, &r.expiresAt, &r.email, &r.userStatus)
		if errors.Is(err, sql.ErrNoRows) {
			earlyDone = true
			return nil
		}
		if err != nil {
			return err
		}
		r.payload = payload.String

		if r.userStatus == "disabled" || r.expiresAt <= nowTS {
			if _, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='expired',payload_json=NULL WHERE id=?`, r.id); err != nil {
				return err
			}
			earlyDone = true
			earlyProcessed = true
			return nil
		}
		if r.purpose == MailPurposeTaskFailure && !userMailPrefEnabled(ctx, tx, r.userID, "task_failure_email_enabled") {
			if _, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='cancelled',payload_json=NULL WHERE id=?`, r.id); err != nil {
				return err
			}
			earlyDone = true
			earlyProcessed = true
			return nil
		}
		if r.purpose == MailPurposeReport && !userMailPrefEnabled(ctx, tx, r.userID, "report_email_enabled") {
			if _, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='cancelled',payload_json=NULL WHERE id=?`, r.id); err != nil {
				return err
			}
			earlyDone = true
			earlyProcessed = true
			return nil
		}
		if customSender == nil && account == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET next_at=?,error_code='SMTP_NOT_CONFIGURED' WHERE id=?`, laterUTC(300), r.id); err != nil {
				return err
			}
			earlyDone = true
			earlyProcessed = false
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='sending',attempts=attempts+1 WHERE id=?`, r.id); err != nil {
			return err
		}
		claimed = &r
		return nil
	})
	if err != nil {
		return false, err
	}
	if earlyDone {
		return earlyProcessed, nil
	}

	fromAddr := "no-reply@stockai.test"
	if account != nil && account.Sender != "" {
		fromAddr = account.Sender
	} else if store.Cfg.SMTPFrom != "" {
		fromAddr = store.Cfg.SMTPFrom
	}

	plain, openErr := keys.Open(claimed.payload, store.SiteID, claimed.userID, claimed.id, "mail")
	if openErr != nil {
		_ = markAuthDeliveryFailure(ctx, store, claimed.id)
		return true, nil
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(plain), &data); err != nil {
		_ = markAuthDeliveryFailure(ctx, store, claimed.id)
		return true, nil
	}

	if claimed.purpose == MailPurposeTaskFailure {
		notice, _ := data["notice"].(string)
		msg := MailMessage{
			From:    fromAddr,
			To:      claimed.email,
			Subject: "StockAI 研究任务失败",
			Body:    notice + "\n\n在 StockAI 任务中心查看执行记录和可用的重试操作。\n",
		}
		sendPreferenceGuardedMail(ctx, store, claimed, msg, account, customSender, "task_failure_email_enabled")
		return true, nil
	}

	if claimed.purpose == MailPurposeReport {
		msg, ok := buildReportMessage(ctx, store, claimed.userID, data)
		if !ok {
			_ = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='cancelled',payload_json=NULL,error_code=NULL WHERE id=? AND state='sending'`, claimed.id)
				return err
			})
			return true, nil
		}
		msg.From = fromAddr
		msg.To = claimed.email
		sendPreferenceGuardedMail(ctx, store, claimed, msg, account, customSender, "report_email_enabled")
		return true, nil
	}

	// Auth mail (verify / reset)
	authPurpose, _ := data["purpose"].(string)
	token, _ := data["token"].(string)
	action := "reset-password"
	subject := "StockAI 重置密码"
	if authPurpose == "verify" {
		action = "verify-email"
		subject = "StockAI 邮箱验证"
	}
	link := strings.TrimRight(store.Cfg.PublicURL, "/") + "/#" + action + "?token=" + token
	msg := MailMessage{
		From:    fromAddr,
		To:      claimed.email,
		Subject: subject,
		Body:    "请打开以下站点链接完成操作：\n" + link + "\n链接仅能使用一次；若非本人操作，请忽略此邮件。",
	}
	var sendErr error
	if customSender != nil {
		sendErr = customSender(msg)
	} else {
		sendErr = TransmitSMTP(*account, msg, nil)
	}
	if sendErr != nil {
		_ = markAuthDeliveryFailure(ctx, store, claimed.id)
		return true, nil
	}
	_ = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET state='sent',payload_json=NULL,error_code=NULL WHERE id=?`, claimed.id)
		return err
	})
	return true, nil
}

func buildReportMessage(ctx context.Context, store *Store, uid string, data map[string]any) (MailMessage, bool) {
	reportID, _ := data["report_id"].(string)
	if reportID == "" {
		return MailMessage{}, false
	}
	var mode, reportDate, mdPath string
	var version int
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT mode,report_date,version,markdown_path FROM personal_reports WHERE id=? AND user_id=?`,
		reportID, uid,
	).Scan(&mode, &reportDate, &version, &mdPath)
	if err != nil {
		return MailMessage{}, false
	}
	fullPath, err := SafeRelativeFile(store.Cfg.DataDir, filepath.ToSlash(mdPath))
	if err != nil {
		return MailMessage{}, false
	}
	bodyBytes, err := os.ReadFile(fullPath)
	if err != nil {
		return MailMessage{}, false
	}
	label, ok := reportLabels[mode]
	if !ok {
		label = "研究报告"
	}
	subject := fmt.Sprintf("StockAI %s %s", label, reportDate)
	if version > 1 {
		subject += fmt.Sprintf(" · 第%d版", version)
	}
	return MailMessage{
		Subject: subject,
		Body:    string(bodyBytes),
	}, true
}

func sendPreferenceGuardedMail(ctx context.Context, store *Store, row *outboxRow, msg MailMessage, account *MailAccount, customSender func(MailMessage) error, prefField string) {
	attempted := false
	beforeSend := func() error {
		if !userMailPrefEnabled(ctx, store.Pool.ReadDB, row.userID, prefField) {
			return errTaskMailCancelled
		}
		if customSender == nil && !SMTPConfigured(ctx, store) {
			return errTaskMailCancelled
		}
		attempted = true
		return nil
	}

	var sendErr error
	if customSender != nil {
		if err := beforeSend(); err != nil {
			sendErr = err
		} else {
			sendErr = customSender(msg)
		}
	} else {
		sendErr = TransmitSMTP(*account, msg, beforeSend)
	}

	var nextState string
	var errCode sql.NullString
	switch {
	case sendErr == nil:
		nextState = "sent"
	case errors.Is(sendErr, errTaskMailCancelled):
		nextState = "cancelled"
	default:
		var smtpErr *SMTPResponseError
		if errors.As(sendErr, &smtpErr) {
			all4xx := len(smtpErr.Codes) > 0
			for _, c := range smtpErr.Codes {
				if c < 400 || c >= 500 {
					all4xx = false
					break
				}
			}
			// Note: row.attempts holds the count BEFORE this attempt was incremented (0 on first try, 1 on second, 2 on third).
			if row.attempts < 2 && all4xx {
				nextState = "retry"
			} else {
				nextState = "failed"
			}
			errCode = sql.NullString{String: "SMTP_REJECTED", Valid: true}
		} else if attempted {
			nextState = "uncertain"
			errCode = sql.NullString{String: "DELIVERY_UNCERTAIN", Valid: true}
		} else if row.attempts < 2 {
			nextState = "retry"
			errCode = sql.NullString{String: "SMTP_CONNECT_FAILED", Valid: true}
		} else {
			nextState = "failed"
			errCode = sql.NullString{String: "SMTP_CONNECT_FAILED", Valid: true}
		}
	}

	_ = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE mail_outbox SET state=?,error_code=?,next_at=?,
			 payload_json=CASE WHEN ?='retry' THEN payload_json ELSE NULL END
			 WHERE id=? AND state='sending'`,
			nextState, errCode, laterUTC(120), nextState, row.id,
		)
		return err
	})
}

func markAuthDeliveryFailure(ctx context.Context, store *Store, id string) error {
	return store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE mail_outbox SET state=CASE WHEN attempts<3 THEN 'retry' ELSE 'failed' END,next_at=?,error_code='SMTP_DELIVERY_FAILED' WHERE id=?`,
			laterUTC(120), id,
		)
		return err
	})
}
