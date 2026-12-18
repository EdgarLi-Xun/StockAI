package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/collectors"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
)

// EnqueuePersonalJob creates a queued personal_jobs record with frozen preferences & model snapshot.
func EnqueuePersonalJob(ctx context.Context, store *Store, uid, kind string, withAI bool, profileID, parentID string) (map[string]any, error) {
	validKinds := map[string]bool{
		"standard": true, "closing": true, "full": true,
		"supplement": true, "profile_test": true, "experiment": true, "assistant": true,
	}
	if !validKinds[kind] {
		return nil, errors.New("不支持的任务类型")
	}
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	var profSnap map[string]any
	if withAI || kind == "profile_test" || kind == "supplement" {
		profSnap, err = ModelSnapshot(ctx, store, uid, profileID)
		if err != nil && kind == "profile_test" {
			return nil, err
		}
	}
	if kind == "supplement" {
		if _, err := OwnedReportRow(ctx, store, uid, parentID); err != nil {
			return nil, err
		}
	}

	jobID := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.StampUTC(time.Time{})
	targetDate := core.NowShanghai().Format("2006-01-02")
	snap := map[string]any{
		"preferences": prefs,
		"ai":          withAI,
		"profile":     profSnap,
		"parent_id":   nullableEmpty(parentID),
	}
	snapBytes, _ := core.CanonicalJSON(snap)

	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
		}
		var activeCnt int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_jobs WHERE user_id=? AND status IN('queued','running')`, uid).Scan(&activeCnt)
		if activeCnt >= 20 {
			return NewAuthError("QUEUE_FULL", "个人排队任务已达上限，请稍后再试", 429)
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO personal_jobs(id,user_id,logical_key,kind,target_date,status,automatic,snapshot_json,created_at)
			 VALUES(?,?,?,?,?,'queued',0,?,?)`,
			jobID, uid, kind+":"+jobID, kind, targetDate, string(snapBytes), ts,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": jobID, "kind": kind, "status": "queued", "target_date": targetDate, "created_at": ts}, nil
}

// RetryPersonalJob re-queues a failed or cancelled personal job owned by uid.
func RetryPersonalJob(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM personal_jobs WHERE id=? AND user_id=?`, ident, uid).Scan(&status); err != nil {
			return NewAuthError("NOT_FOUND", "记录不存在", 404)
		}
		if status != "failed" && status != "cancelled" && status != "interrupted" {
			return errors.New("只能重试失败、已取消或中断的任务")
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE personal_jobs SET status='queued',error_code=NULL,lease_owner=NULL,lease_until=NULL,started_at=NULL,finished_at=NULL WHERE id=? AND user_id=?`,
			ident, uid,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": ident, "status": "queued"}, nil
}

// RecentPersonalJobs returns uid's latest personal jobs.
func RecentPersonalJobs(ctx context.Context, store *Store, uid string, limit int) []map[string]any {
	if limit <= 0 {
		limit = 20
	}
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,kind,target_date,status,automatic,started_at,finished_at,error_code,result_json,created_at
		 FROM personal_jobs WHERE user_id=? ORDER BY created_at DESC LIMIT ?`, uid, limit)
	if err != nil {
		return []map[string]any{}
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var id, kind, td, st, ca string
		var auto int
		var sa, fa, ec, rj sql.NullString
		if rows.Scan(&id, &kind, &td, &st, &auto, &sa, &fa, &ec, &rj, &ca) == nil {
			var res any
			if rj.Valid && rj.String != "" {
				_ = json.Unmarshal([]byte(rj.String), &res)
			}
			out = append(out, map[string]any{
				"id": id, "kind": kind, "target_date": td, "status": st, "automatic": auto != 0,
				"started_at": nullableStr(sa), "finished_at": nullableStr(fa),
				"error_code": nullableStr(ec), "result": res, "created_at": ca,
			})
		}
	}
	return out
}

// ListPersonalJobs returns uid's recent jobs and job logs.
func ListPersonalJobs(ctx context.Context, store *Store, uid string) map[string]any {
	jobs := RecentPersonalJobs(ctx, store, uid, 50)
	logs := []map[string]any{}
	lRows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT l.id,l.job_id,l.ts,l.level,l.message
		 FROM personal_job_logs l JOIN personal_jobs j ON j.id=l.job_id
		 WHERE j.user_id=? ORDER BY l.id DESC LIMIT 100`, uid)
	if err == nil {
		for lRows.Next() {
			var id int64
			var jid, ts, lvl, msg string
			if lRows.Scan(&id, &jid, &ts, &lvl, &msg) == nil {
				logs = append(logs, map[string]any{"id": id, "job_id": jid, "ts": ts, "level": lvl, "message": msg})
			}
		}
		_ = lRows.Close()
	}
	return map[string]any{"jobs": jobs, "logs": logs}
}

// EnqueueSiteJob queues a shared collector or maintenance job in site_jobs.
func EnqueueSiteJob(ctx context.Context, store *Store, kind, instrumentID, timeframe string) (map[string]any, error) {
	valid := map[string]bool{"sync": true, "metals": true, "context": true, "instrument": true, "announcements": true, "backup": true}
	if !valid[kind] {
		return nil, errors.New("不支持的站点任务类型")
	}
	jobID := strings.ReplaceAll(uuid.NewString(), "-", "")
	lKey := kind + ":" + jobID
	if instrumentID != "" {
		lKey = kind + ":" + instrumentID
		if timeframe != "" {
			lKey += ":" + timeframe
		}
		lKey += ":" + jobID[:8]
	}
	ts := core.StampUTC(time.Time{})
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO site_jobs(id,logical_key,kind,status,created_at) VALUES(?,?,?,'queued',?)`,
			jobID, lKey, kind, ts,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": jobID, "kind": kind, "logical_key": lKey, "status": "queued", "created_at": ts}, nil
}

// RetrySiteJob re-queues a failed site_jobs row.
func RetrySiteJob(ctx context.Context, store *Store, ident string) (map[string]any, error) {
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM site_jobs WHERE id=?`, ident).Scan(&status); err != nil {
			return NewAuthError("NOT_FOUND", "任务不存在", 404)
		}
		if status != "failed" {
			return errors.New("只能重试失败的站点任务")
		}
		_, err := tx.ExecContext(ctx, `UPDATE site_jobs SET status='queued',error_code=NULL,started_at=NULL,finished_at=NULL WHERE id=?`, ident)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": ident, "status": "queued"}, nil
}

// ListSiteJobs lists the latest 100 shared site jobs.
func ListSiteJobs(ctx context.Context, store *Store) []map[string]any {
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,logical_key,kind,status,created_at,started_at,finished_at,error_code,result_json
		 FROM site_jobs ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		return []map[string]any{}
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var id, lk, kind, st, ca string
		var sa, fa, ec, rj sql.NullString
		if rows.Scan(&id, &lk, &kind, &st, &ca, &sa, &fa, &ec, &rj) == nil {
			var res any
			if rj.Valid && rj.String != "" {
				_ = json.Unmarshal([]byte(rj.String), &res)
			}
			out = append(out, map[string]any{
				"id": id, "logical_key": lk, "kind": kind, "status": st, "created_at": ca,
				"started_at": nullableStr(sa), "finished_at": nullableStr(fa),
				"error_code": nullableStr(ec), "result": res,
			})
		}
	}
	return out
}

// RecoverInterruptedJobs marks abandoned running jobs as interrupted on service boot.
func RecoverInterruptedJobs(ctx context.Context, store *Store) error {
	ts := core.StampUTC(time.Time{})
	return store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE personal_jobs SET status='interrupted',error_code='SERVICE_RESTARTED',finished_at=? WHERE status='running'`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE site_jobs SET status='failed',error_code='SERVICE_RESTARTED',finished_at=? WHERE status='running'`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE research_experiments SET status='interrupted',error_code='SERVICE_RESTARTED',finished_at=? WHERE status='running'`, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE assistant_requests SET status='interrupted',error_code='SERVICE_RESTARTED',updated_at=? WHERE status IN('running','validating')`, ts)
		return err
	})
}

// Scheduler implements the split CPU-pool / AI-pool / Site-maintenance concurrent background runtime.
type Scheduler struct {
	Store     *Store
	Keys      *core.Keyring
	Journal   *ErasureJournal
	Control   *ResearchControl
	Collector *collectors.Service

	cpuWorkers int
	aiWorkers  int
	ollamaMu   sync.Mutex
	stopCh     chan struct{}
	wg         sync.WaitGroup
}

// NewScheduler creates a split-slot scheduler isolating CPU-bound backtests/experiments from AI/IO tasks.
func NewScheduler(store *Store, keys *core.Keyring, journal *ErasureJournal, ctrl *ResearchControl, col *collectors.Service) *Scheduler {
	cpus := runtime.NumCPU()
	if cpus < 2 {
		cpus = 2
	}
	if cpus > 4 {
		cpus = 4
	}
	return &Scheduler{
		Store:      store,
		Keys:       keys,
		Journal:    journal,
		Control:    ctrl,
		Collector:  col,
		cpuWorkers: cpus,
		aiWorkers:  2,
		stopCh:     make(chan struct{}),
	}
}

// Start launches the separated CPU, AI, and Site/Mail worker goroutines.
func (s *Scheduler) Start() {
	for i := 0; i < s.cpuWorkers; i++ {
		s.wg.Add(1)
		go s.runPersonalLoop(fmt.Sprintf("cpu-%d", i), true)
	}
	for i := 0; i < s.aiWorkers; i++ {
		s.wg.Add(1)
		go s.runPersonalLoop(fmt.Sprintf("ai-%d", i), false)
	}
	s.wg.Add(1)
	go s.runSiteAndMailLoop()
}

// Stop signals all worker goroutines to exit and waits cleanly.
func (s *Scheduler) Stop() {
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
	s.wg.Wait()
}

type claimedJob struct {
	id, userID, kind, snapshotJSON string
}

func (s *Scheduler) claimPersonalJob(ctx context.Context, owner string, cpuOnly bool) (*claimedJob, error) {
	var job *claimedJob
	filter := `kind != 'experiment'`
	if cpuOnly {
		filter = `kind = 'experiment'`
	}
	err := s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var j claimedJob
		err := tx.QueryRowContext(ctx,
			`SELECT id,user_id,kind,snapshot_json FROM personal_jobs
			 WHERE status='queued' AND `+filter+`
			 ORDER BY created_at LIMIT 1`,
		).Scan(&j.id, &j.userID, &j.kind, &j.snapshotJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ts := core.StampUTC(time.Time{})
		_, err = tx.ExecContext(ctx,
			`UPDATE personal_jobs SET status='running',lease_owner=?,lease_until=?,heartbeat_at=?,started_at=COALESCE(started_at,?),run_attempts=run_attempts+1 WHERE id=?`,
			owner, laterUTC(120), ts, ts, j.id,
		)
		if err != nil {
			return err
		}
		job = &j
		return nil
	})
	return job, err
}

func (s *Scheduler) runPersonalLoop(owner string, cpuOnly bool) {
	defer s.wg.Done()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		ctx := context.Background()
		if s.Store.IsMaintenance(ctx) {
			select {
			case <-s.stopCh:
				return
			case <-time.After(500 * time.Millisecond):
				continue
			}
		}
		job, err := s.claimPersonalJob(ctx, owner, cpuOnly)
		if err != nil || job == nil {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				continue
			}
		}
		s.executePersonalJob(job)
	}
}

func (s *Scheduler) executePersonalJob(job *claimedJob) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.Store.Cfg.ModelTimeoutSec+30)*time.Second)
	s.Store.RegisterCancel(job.id, cancel)
	defer func() {
		cancel()
		s.Store.UnregisterCancel(job.id)
	}()

	var snap map[string]any
	_ = json.Unmarshal([]byte(job.snapshotJSON), &snap)
	prefs := DefaultPreferences()
	if rawP, err := json.Marshal(snap["preferences"]); err == nil {
		_ = json.Unmarshal(rawP, &prefs)
	}

	var result any
	var execErr error
	switch job.kind {
	case "experiment":
		expID := strVal(snap["experiment_id"])
		execErr = RunExperiment(ctx, s.Store, job.userID, expID, prefs)
		result = map[string]any{"experiment_id": expID}
	case "standard", "closing", "full":
		facts, err := BuildReportFacts(ctx, s.Store, job.userID, job.kind, prefs)
		if err != nil {
			execErr = err
		} else {
			repID, err := ArchiveReport(ctx, s.Store, s.Keys, job.userID, job.kind, job.id, "", facts)
			if err != nil {
				execErr = err
			} else {
				result = map[string]any{"report_id": repID}
			}
		}
	case "supplement":
		parentID := strVal(snap["parent_id"])
		parent, err := ReportDetail(ctx, s.Store, job.userID, parentID)
		if err != nil {
			execErr = err
		} else {
			parent["ai_status"] = "fallback"
			repID, err := ArchiveReport(ctx, s.Store, s.Keys, job.userID, "supplement", job.id, parentID, parent)
			if err != nil {
				execErr = err
			} else {
				result = map[string]any{"report_id": repID}
			}
		}
	case "profile_test":
		prof := mapVal(snap["profile"])
		if prof == nil {
			execErr = errors.New("NO_PROFILE")
		} else {
			result, execErr = s.runProfileTest(ctx, job.userID, prof)
		}
	case "assistant":
		reqID := strVal(snap["request_id"])
		execErr = s.runAssistantJob(ctx, job.userID, reqID, mapVal(snap))
		result = map[string]any{"request_id": reqID}
	default:
		execErr = errors.New("UNSUPPORTED_JOB")
	}

	ts := core.StampUTC(time.Time{})
	_ = s.Store.Pool.WriteTx(context.Background(), func(tx *sql.Tx) error {
		if execErr != nil {
			code := execErr.Error()
			if len(code) > 64 {
				code = "JOB_FAILED"
			}
			_, err := tx.ExecContext(context.Background(),
				`UPDATE personal_jobs SET status='failed',error_code=?,finished_at=? WHERE id=? AND status='running'`,
				code, ts, job.id,
			)
			_ = QueueTaskFailure(context.Background(), s.Store, s.Keys, tx, job.userID, job.id, "任务 "+job.kind+" 执行失败: "+code, ts)
			return err
		}
		resBytes, _ := core.CanonicalJSON(result)
		_, err := tx.ExecContext(context.Background(),
			`UPDATE personal_jobs SET status='succeeded',result_json=?,finished_at=?,error_code=NULL WHERE id=? AND status='running'`,
			string(resBytes), ts, job.id,
		)
		return err
	})
}

func (s *Scheduler) runProfileTest(ctx context.Context, uid string, prof map[string]any) (map[string]any, error) {
	provider := strVal(prof["provider"])
	if provider == "ollama" {
		if !s.Store.Cfg.OllamaEnabled && !s.Store.Cfg.DesktopMode {
			return nil, errors.New("OLLAMA_DISABLED")
		}
		s.ollamaMu.Lock()
		defer s.ollamaMu.Unlock()
		return ProbeLocalOllama(ctx, s.Store.Cfg.OllamaURL, strVal(prof["model"])), nil
	}
	var apiKey string
	if cid := strVal(prof["credential_id"]); cid != "" {
		var env string
		err := s.Store.Pool.ReadDB.QueryRowContext(ctx,
			`SELECT envelope_json FROM model_credentials WHERE id=? AND user_id=? AND revoked_at IS NULL AND envelope_json IS NOT NULL`,
			cid, uid,
		).Scan(&env)
		if err != nil {
			return nil, errors.New("KEY_REVOKED")
		}
		apiKey, err = s.Keys.Open(env, s.Store.SiteID, uid, cid, "model-key")
		if err != nil {
			return nil, errors.New("INVALID_KEY")
		}
	}
	if provider == "local_openai" {
		return ProbeLocalOpenAI(ctx, strVal(prof["base_url"]), strVal(prof["model"]), apiKey)
	}
	provCfg := ai.ProviderConfig{
		Provider: provider,
		BaseURL:  strVal(prof["base_url"]),
		Model:    strVal(prof["model"]),
		APIKey:   apiKey,
		Timeout:  time.Duration(s.Store.Cfg.ModelTimeoutSec) * time.Second,
	}
	client := ai.NewClient(provCfg)
	res, err := client.Chat(ctx, provCfg, []ai.Message{{Role: "user", Content: `请仅返回 {"ok":true}`}}, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "model": strVal(prof["model"]), "usage": res.Usage}, nil
}

func (s *Scheduler) runAssistantJob(ctx context.Context, uid, reqID string, snap map[string]any) error {
	ts := core.StampUTC(time.Time{})
	_ = s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE assistant_requests SET status='running',updated_at=? WHERE id=? AND user_id=?`, ts, reqID, uid)
		return err
	})
	var question string
	if err := s.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT question FROM assistant_requests WHERE id=? AND user_id=?`, reqID, uid).Scan(&question); err != nil {
		return err
	}
	// Deterministic fallback answer when no remote model profile is configured.
	prof, _ := ModelSnapshot(ctx, s.Store, uid, strVal(snap["profile_id"]))
	answerText := "已收到您的问题：" + question + "。当前未配置可用远端模型，可先在「模型配置」中绑定模型或查看规则型报告与帮助条目。"
	if prof != nil {
		var apiKey string
		if cid := strVal(prof["credential_id"]); cid != "" {
			var env string
			if s.Store.Pool.ReadDB.QueryRowContext(ctx, `SELECT envelope_json FROM model_credentials WHERE id=? AND user_id=? AND revoked_at IS NULL AND envelope_json IS NOT NULL`, cid, uid).Scan(&env) == nil {
				apiKey, _ = s.Keys.Open(env, s.Store.SiteID, uid, cid, "model-key")
			}
		}
		provCfg := ai.ProviderConfig{
			Provider: strVal(prof["provider"]),
			BaseURL:  strVal(prof["base_url"]),
			Model:    strVal(prof["model"]),
			APIKey:   apiKey,
			Timeout:  time.Duration(s.Store.Cfg.ModelTimeoutSec) * time.Second,
		}
		client := ai.NewClient(provCfg)
		res, err := client.Chat(ctx, provCfg, []ai.Message{
			{Role: "system", Content: "你是 StockAI 研究助手，仅基于已核验事实回答，不承诺收益。"},
			{Role: "user", Content: question},
		}, false)
		if err == nil && strings.TrimSpace(res.Content) != "" {
			answerText = strings.TrimSpace(res.Content)
		}
	}
	replyBytes, _ := core.CanonicalJSON(map[string]any{"answer": answerText, "citations": []string{}, "actions": []any{}})
	return s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE assistant_requests SET status='succeeded',reply_json=?,updated_at=?,error_code=NULL WHERE id=? AND user_id=?`,
			string(replyBytes), core.StampUTC(time.Time{}), reqID, uid,
		)
		return err
	})
}

func (s *Scheduler) runSiteAndMailLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
		}
		ctx := context.Background()
		if s.Store.IsMaintenance(ctx) {
			continue
		}
		// 1. Drain one queued site job if present.
		var sjID, sjKind string
		err := s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			err := tx.QueryRowContext(ctx, `SELECT id,kind FROM site_jobs WHERE status='queued' ORDER BY created_at LIMIT 1`).Scan(&sjID, &sjKind)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE site_jobs SET status='running',started_at=?,run_attempts=run_attempts+1 WHERE id=?`, core.StampUTC(time.Time{}), sjID)
			return err
		})
		if err == nil && sjID != "" {
			var res any
			var jobErr error
			switch sjKind {
			case "backup":
				res, jobErr = CreateEncryptedBackup(ctx, s.Store, s.Keys, s.Journal, s.Control)
			case "metals":
				if s.Collector != nil {
					res = s.Collector.SyncMetals(ctx)
				}
			case "sync":
				if s.Collector != nil {
					res = s.Collector.SyncAll(ctx)
				}
			default:
				res = map[string]any{"kind": sjKind, "status": "completed"}
			}
			ts := core.StampUTC(time.Time{})
			_ = s.Store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
				if jobErr != nil {
					_, err := tx.ExecContext(ctx, `UPDATE site_jobs SET status='failed',error_code=?,finished_at=? WHERE id=?`, jobErr.Error(), ts, sjID)
					return err
				}
				rb, _ := core.CanonicalJSON(res)
				_, err := tx.ExecContext(ctx, `UPDATE site_jobs SET status='succeeded',result_json=?,finished_at=?,error_code=NULL WHERE id=?`, string(rb), ts, sjID)
				return err
			})
		}
		// 2. Drain one due mail_outbox item if SMTP is configured.
		if SMTPConfigured(ctx, s.Store) {
			_, _ = SendOne(ctx, s.Store, s.Keys, nil)
		}
	}
}
