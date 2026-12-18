package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

func setupTestCloudEnv(t *testing.T) (*Store, *core.Keyring, *ErasureJournal, *ResearchControl, string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	idFile := filepath.Join(root, "age-identity.txt")
	if err := os.WriteFile(idFile, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(root, "keys.json")
	keys, err := core.CreateKeyring(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		DataDir:      filepath.Join(root, "data"),
		ErasuresDir:  filepath.Join(root, "erasures"),
		KeyFile:      keyPath,
		AgeRecipient: id.Recipient().String(),
		PublicURL:    "https://stockai.example.com",
		SMTPFrom:     "noreply@stockai.example.com",
	}
	store, err := OpenStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	journal := NewErasureJournal(store, keys)
	if err := journal.Create(); err != nil {
		t.Fatal(err)
	}
	ctrl, err := NewResearchControl(ctx, store, keys)
	if err != nil {
		t.Fatal(err)
	}
	return store, keys, journal, ctrl, idFile
}

func TestErasureJournalMultiKeyRotateTamperAndRollback(t *testing.T) {
	_, keys, journal, _, _ := setupTestCloudEnv(t)

	if err := journal.Append("user_1"); err != nil {
		t.Fatal(err)
	}
	if err := journal.Append("user_1"); err != nil { // idempotent
		t.Fatal(err)
	}
	// Rotate master keyring and append another erasure event signed by key v2.
	if ver, err := keys.Rotate(); err != nil || ver != 2 {
		t.Fatalf("rotate failed: %d %v", ver, err)
	}
	if err := journal.Append("user_2"); err != nil {
		t.Fatal(err)
	}
	events, err := journal.Verify()
	if err != nil || len(events) != 2 || events[0].KeyVersion != 1 || events[1].KeyVersion != 2 {
		t.Fatalf("unexpected events after rotation: %+v err=%v", events, err)
	}

	// Snapshot authority.sqlite3 at seq=2, append seq=3, then replace db with seq=2 snapshot -> rollback rejected.
	dbAt2, err := os.ReadFile(journal.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Append("user_3"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal.Path, dbAt2, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Verify(); err == nil || !strings.Contains(err.Error(), "回退") {
		t.Fatalf("expected rollback detection error, got %v", err)
	}
}

func TestNativeAgeBackupEraseAndRestoreReconcile(t *testing.T) {
	ctx := context.Background()
	store, keys, journal, ctrl, idFile := setupTestCloudEnv(t)

	ts := core.StampUTC(time.Time{})
	// Seed two users, settings, credentials, jobs, reports, and research objects.
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, u := range []struct{ id, email string }{
			{"u_keep", "keep@example.com"},
			{"u_erase", "erase@example.com"},
		} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO users(id,email,password_hash,role,status,verified_at,created_at) VALUES(?,?,?,'user','active',?,?)`,
				u.id, u.email, "$argon2id$dummy", ts, ts,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO user_settings(user_id,payload_json) VALUES(?,?)`,
				u.id, `{"automatic_ai":true,"report_email_enabled":true}`,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at,created_at) VALUES(?,?,?,?,?)`,
				"sess_"+u.id, u.id, "csrf_"+u.id, laterUTC(3600), ts,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO report_series(id,user_id,kind,target_date) VALUES(?,?,'standard','2026-12-18')`,
				"ser_"+u.id, u.id,
			); err != nil {
				return err
			}
			mdRel := "reports/" + u.id + "/r1.md"
			htmlRel := "reports/" + u.id + "/r1.html"
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO personal_reports(id,user_id,series_id,version,mode,report_date,generated_at,payload_json,markdown_path,html_path)
				 VALUES(?,?,?,1,'standard','2026-12-18',?,'{}',?,?)`,
				"rep_"+u.id, u.id, "ser_"+u.id, ts, mdRel, htmlRel,
			); err != nil {
				return err
			}
		}
		// Model profile + credential + running job + alert rule + deletable topic for u_keep.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO model_profiles(id,user_id,name,current_version,active,needs_reconnect,created_at)
			 VALUES('prof_1','u_keep','OpenAI',1,1,0,?)`, ts,
		); err != nil {
			return err
		}
		sealedKey, err := keys.Seal("sk-secret-key", store.SiteID, "u_keep", "cred_1", "model_credential")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO model_credentials(id,user_id,profile_id,envelope_json,key_hint,created_at)
			 VALUES('cred_1','u_keep','prof_1',?,'-key',?)`, sealedKey, ts,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO personal_jobs(id,user_id,logical_key,kind,target_date,status,snapshot_json,created_at)
			 VALUES('job_1','u_keep','lk_1','report','2026-12-18','running','{}',?)`, ts,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO research_objects(id,user_id,kind,version,status,created_at,updated_at,payload_json)
			 VALUES('alert_1','u_keep','alert',1,'active',?,?,'{"enabled":true,"name":"MA交叉"}')`, ts, ts,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO research_objects(id,user_id,kind,version,status,created_at,updated_at,payload_json)
			 VALUES('topic_del','u_keep','topic',1,'active',?,?,'{"title":"待删除主题"}')`, ts, ts,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write archived report files on disk for both users.
	for _, uid := range []string{"u_keep", "u_erase"} {
		dir := filepath.Join(store.Cfg.DataDir, "reports", uid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "r1.md"), []byte("# Report "+uid+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "r1.html"), []byte("<h1>"+uid+"</h1>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Create encrypted native age backup BEFORE erasing u_erase and BEFORE deleting topic_del.
	rec, err := CreateEncryptedBackup(ctx, store, keys, journal, ctrl)
	if err != nil {
		t.Fatalf("CreateEncryptedBackup failed: %v", err)
	}
	listed, err := ListBackups(store, journal)
	if err != nil || len(listed) != 1 || !listed[0].Available || listed[0].ID != rec.ID {
		t.Fatalf("unexpected ListBackups: %+v err=%v", listed, err)
	}

	// 2. Irreversibly erase u_erase and delete topic_del in independent authorities.
	if err := journal.Append("u_erase"); err != nil {
		t.Fatal(err)
	}
	if err := PurgeUser(ctx, store, "u_erase"); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Delete("u_keep", "topic", "topic_del"); err != nil {
		t.Fatal(err)
	}

	// 3. Restore from the OLD pre-erasure backup!
	res, err := RestoreEncryptedBackup(ctx, store, keys, journal, ctrl, rec.ID, idFile)
	if err != nil {
		t.Fatalf("RestoreEncryptedBackup failed: %v", err)
	}
	if res.Restored != rec.ID || res.ErasedUsersApplied != 1 || !res.ReconnectRequired || res.RestorePoint == "" {
		t.Fatalf("unexpected restore result: %+v", res)
	}

	// 4. Verify all post-restore security invariants!
	var cnt int
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id='u_erase'`).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("erased user u_erase resurrected after restore!")
	}
	if _, err := os.Stat(filepath.Join(store.Cfg.DataDir, "reports", "u_erase", "r1.md")); !os.IsNotExist(err) {
		t.Fatalf("erased user report file survived restore!")
	}
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id='u_keep'`).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("u_keep missing after restore")
	}
	if _, err := os.Stat(filepath.Join(store.Cfg.DataDir, "reports", "u_keep", "r1.md")); err != nil {
		t.Fatalf("u_keep report file missing after restore: %v", err)
	}
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM research_objects WHERE id='topic_del'`).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("deleted research object topic_del resurrected after restore!")
	}
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("sessions must be wiped after restore")
	}
	var env sql.NullString
	var needsReconnect int
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT envelope_json FROM model_credentials WHERE id='cred_1'`).Scan(&env)
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT needs_reconnect FROM model_profiles WHERE id='prof_1'`).Scan(&needsReconnect)
	if env.Valid || needsReconnect != 1 {
		t.Fatalf("credentials must be revoked and profile marked needs_reconnect=1; got env.Valid=%v reconnect=%d", env.Valid, needsReconnect)
	}
	var jobStatus, jobErr string
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT status,error_code FROM personal_jobs WHERE id='job_1'`).Scan(&jobStatus, &jobErr)
	if jobStatus != "cancelled" || jobErr != "RESTORE_REQUIRES_REVIEW" {
		t.Fatalf("expected cancelled job, got %s %s", jobStatus, jobErr)
	}
	var alertStatus, alertPayload string
	var alertVer int
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT status,version,payload_json FROM research_objects WHERE id='alert_1'`).Scan(&alertStatus, &alertVer, &alertPayload)
	if alertStatus != "disabled" || alertVer != 2 || !strings.Contains(alertPayload, `"RESTORE_REQUIRES_REVIEW"`) {
		t.Fatalf("expected disabled alert v2, got %s v%d %s", alertStatus, alertVer, alertPayload)
	}
	var settingsJSON string
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM user_settings WHERE user_id='u_keep'`).Scan(&settingsJSON)
	var sMap map[string]any
	_ = json.Unmarshal([]byte(settingsJSON), &sMap)
	if autoAI, _ := sMap["automatic_ai"].(bool); autoAI {
		t.Fatalf("expected automatic_ai=false after restore, got %s", settingsJSON)
	}
}

func TestResearchControlUsageCapsAndKnownTokens(t *testing.T) {
	_, _, _, ctrl, _ := setupTestCloudEnv(t)

	dailyCap := 1
	monthlyCap := 10
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, core.ShanghaiTZ)
	if _, err := ctrl.Reserve("u1", "call_1", "p1", "report", &dailyCap, &monthlyCap, at); err != nil {
		t.Fatalf("first reserve should succeed: %v", err)
	}
	if _, err := ctrl.Reserve("u1", "call_2", "p1", "report", &dailyCap, &monthlyCap, at); err == nil {
		t.Fatalf("expected daily USAGE_LIMIT rejection")
	} else {
		var ae *AuthError
		if !errors.As(err, &ae) || ae.Code != "USAGE_LIMIT" || ae.Status != 409 {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if err := ctrl.Transition("call_1", "received", map[string]any{"eval_count": 120, "prompt_eval_count": 80}); err != nil {
		t.Fatal(err)
	}
	if KnownTokens(map[string]any{}) != nil {
		t.Fatalf("unknown token usage must remain nil")
	}
	if uCount, _, err := ctrl.Verify(); err != nil || uCount != 1 {
		t.Fatalf("verify failed: uCount=%d err=%v", uCount, err)
	}
}

func TestSMTPSettingsAndMailOutboxStateMachine(t *testing.T) {
	ctx := context.Background()
	store, keys, _, _, _ := setupTestCloudEnv(t)

	// 1. Save encrypted SMTP settings and verify view & decryption.
	view, err := SaveSMTPSettings(ctx, store, keys, "admin_1", map[string]any{
		"provider": "qq",
		"enabled":  true,
		"username": "bot@qq.com",
		"sender":   "bot@qq.com",
		"password": "secret-auth-code-9876",
	})
	if err != nil {
		t.Fatalf("SaveSMTPSettings failed: %v", err)
	}
	if view["password_hint"] != "9876" || view["configured"] != true || view["host"] != "smtp.qq.com" {
		t.Fatalf("unexpected smtp view: %+v", view)
	}
	acct := EffectiveMailAccount(ctx, store, keys)
	if acct == nil || acct.Password != "secret-auth-code-9876" || acct.Port != 465 || acct.StartTLS {
		t.Fatalf("unexpected effective mail account: %+v", acct)
	}

	ts := core.StampUTC(time.Time{})
	// 2. Seed active verified user with report + task_failure email enabled + an archived report file.
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users(id,email,password_hash,role,status,verified_at,created_at) VALUES('u1','u1@example.com','x','user','active',?,?)`, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_settings(user_id,payload_json) VALUES('u1','{"task_failure_email_enabled":true,"report_email_enabled":true}')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO report_series(id,user_id,kind,target_date) VALUES('s1','u1','standard','2026-12-18')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO personal_reports(id,user_id,series_id,version,mode,report_date,generated_at,payload_json,markdown_path,html_path)
			 VALUES('rep1','u1','s1',2,'standard','2026-12-18',?,'{}','reports/u1/rep1.md','reports/u1/rep1.html')`, ts); err != nil {
			return err
		}
		if err := QueueAuthMail(ctx, keys, tx, "auth:1", store.SiteID, "u1", "verify", "tok_verify_123", 3600); err != nil {
			return err
		}
		_, _ = tx.ExecContext(ctx, `UPDATE mail_outbox SET created_at=?,next_at=? WHERE id='auth:1'`,
			core.StampUTC(time.Now().UTC().Add(-3*time.Second)), core.StampUTC(time.Now().UTC().Add(-3*time.Second)))
		ts2 := core.StampUTC(time.Now().UTC().Add(-2 * time.Second))
		if err := QueueReport(ctx, store, keys, tx, "u1", "rep1", ts2); err != nil {
			return err
		}
		ts3 := core.StampUTC(time.Now().UTC().Add(-1 * time.Second))
		if err := QueueTaskFailure(ctx, store, keys, tx, "u1", "job_fail_1", "抓取超时", ts3); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	repDir := filepath.Join(store.Cfg.DataDir, "reports", "u1")
	_ = os.MkdirAll(repDir, 0o700)
	_ = os.WriteFile(filepath.Join(repDir, "rep1.md"), []byte("# 早报正文\n"), 0o600)

	// 3. Process auth mail -> sent & payload wiped.
	var sent []MailMessage
	ok, err := SendOne(ctx, store, keys, func(m MailMessage) error {
		sent = append(sent, m)
		return nil
	})
	if err != nil || !ok || len(sent) != 1 || !strings.Contains(sent[0].Body, "tok_verify_123") {
		t.Fatalf("auth mail send failed: ok=%v err=%v sent=%+v", ok, err, sent)
	}
	var st string
	var payload sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT state,payload_json FROM mail_outbox WHERE id='auth:1'`).Scan(&st, &payload)
	if st != "sent" || payload.Valid {
		t.Fatalf("expected sent with NULL payload, got state=%s valid=%v", st, payload.Valid)
	}

	// 4. Process report mail -> sent with versioned subject.
	ok, err = SendOne(ctx, store, keys, func(m MailMessage) error {
		sent = append(sent, m)
		return nil
	})
	if err != nil || !ok || len(sent) != 2 || !strings.Contains(sent[1].Subject, "标准版早报") || !strings.Contains(sent[1].Subject, "第2版") {
		t.Fatalf("report mail send failed: ok=%v err=%v sent=%+v", ok, err, sent)
	}

	// 5. Process task failure mail: first 451 transient -> retry (keeps payload), then 550 permanent -> failed & payload wiped.
	ok, err = SendOne(ctx, store, keys, func(m MailMessage) error {
		return &SMTPResponseError{Codes: []int{451}, Err: errors.New("temp")}
	})
	if err != nil || !ok {
		t.Fatalf("expected 451 attempt processed: ok=%v err=%v", ok, err)
	}
	var errCode sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT state,error_code,payload_json FROM mail_outbox WHERE id='task-failure:job_fail_1'`).Scan(&st, &errCode, &payload)
	if st != "retry" || errCode.String != "SMTP_REJECTED" || !payload.Valid {
		t.Fatalf("expected retry retaining payload on 451, got state=%s err=%s valid=%v", st, errCode.String, payload.Valid)
	}
	// Make it due immediately and return 550 permanent reject.
	_ = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET next_at=? WHERE id='task-failure:job_fail_1'`, ts)
		return err
	})
	ok, err = SendOne(ctx, store, keys, func(m MailMessage) error {
		return &SMTPResponseError{Codes: []int{550}, Err: errors.New("user unknown")}
	})
	if err != nil || !ok {
		t.Fatalf("expected 550 attempt processed: ok=%v err=%v", ok, err)
	}
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT state,error_code,payload_json FROM mail_outbox WHERE id='task-failure:job_fail_1'`).Scan(&st, &errCode, &payload)
	if st != "failed" || errCode.String != "SMTP_REJECTED" || payload.Valid {
		t.Fatalf("expected permanent failed with NULL payload on 550, got state=%s err=%s valid=%v", st, errCode.String, payload.Valid)
	}
}
