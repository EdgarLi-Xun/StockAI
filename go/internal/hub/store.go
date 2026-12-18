package hub

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/google/uuid"
)

const (
	Version       = "3.2.30"
	MaxObject     = 32 * 1024 * 1024
	DefaultQuota  = 1024 * 1024 * 1024
)

var safePathRe = regexp.MustCompile(`^(?:(?:objects|heads)/[0-9a-f]{64}\.bin|head\.bin)$`)

// SafePath matches backend/sync/transports.py safe_path().
func SafePath(p string) error {
	if !safePathRe.MatchString(p) {
		return &HubError{Code: "CORRUPT", Status: 400}
	}
	return nil
}

// HubError carries stable machine-readable code and HTTP status matching backend/hub/app.py.
type HubError struct {
	Code   string
	Status int
}

func (e *HubError) Error() string { return e.Code }

// Config configures the independent StockAI Sync Hub.
type Config struct {
	DataDir        string
	ControlDir     string
	MaxSpaceBytes  int64
	Dev            bool
	BehindTLSProxy bool
}

// ConfigFromEnv loads Config from STOCKAI_HUB_* environment variables matching Python Config.environment().
func ConfigFromEnv() Config {
	dataDir := os.Getenv("STOCKAI_HUB_DATA_DIR")
	if dataDir == "" {
		dataDir = "hub-data"
	}
	ctrlDir := os.Getenv("STOCKAI_HUB_CONTROL_DIR")
	if ctrlDir == "" {
		ctrlDir = "hub-control"
	}
	maxBytes := int64(DefaultQuota)
	if raw := os.Getenv("STOCKAI_HUB_SPACE_BYTES"); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			maxBytes = v
		}
	}
	absData, _ := filepath.Abs(dataDir)
	absCtrl, _ := filepath.Abs(ctrlDir)
	return Config{
		DataDir:        absData,
		ControlDir:     absCtrl,
		MaxSpaceBytes:  maxBytes,
		Dev:            os.Getenv("STOCKAI_HUB_DEV") == "1",
		BehindTLSProxy: os.Getenv("STOCKAI_HUB_BEHIND_TLS_PROXY") == "1",
	}
}

func isPathWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

// Store manages the Hub SQLite state, HMAC-chained authority.jsonl, head.json anchor, and ciphertext object store.
type Store struct {
	Cfg           Config
	Pool          *db.Pool
	mu            sync.Mutex
	key           []byte
	logPath       string
	anchorPath    string
	keyPath       string
	seq           int64
	chain         string
	ready         bool
	recovering    bool
	needsRecovery bool
}

// Actor represents either an authenticated user session or a bound device.
type Actor struct {
	ID         string
	UserID     string
	Email      string
	SpaceID    string
	DeviceName string
	Active     int
	Generation int
	IsDevice   bool
}

// OpenStore initializes or opens a Hub Store, verifying the HMAC authority chain and replaying unapplied entries.
func OpenStore(cfg Config) (*Store, error) {
	absData, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	absCtrl, err := filepath.Abs(cfg.ControlDir)
	if err != nil {
		return nil, err
	}
	cfg.DataDir = absData
	cfg.ControlDir = absCtrl
	if cfg.MaxSpaceBytes <= 0 {
		cfg.MaxSpaceBytes = DefaultQuota
	}
	if isPathWithin(absCtrl, absData) {
		return nil, errors.New("Hub 控制目录必须独立于业务数据")
	}
	if err := os.MkdirAll(absData, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absCtrl, 0o700); err != nil {
		return nil, err
	}

	dbPath := filepath.Join(absData, "hub.sqlite3")
	logPath := filepath.Join(absCtrl, "authority.jsonl")
	anchorPath := filepath.Join(absCtrl, "head.json")
	keyPath := filepath.Join(absCtrl, "key")

	if _, err := os.Stat(keyPath); errors.Is(err, os.ErrNotExist) {
		_, dbErr := os.Stat(dbPath)
		_, logErr := os.Stat(logPath)
		if dbErr == nil || logErr == nil {
			return nil, errors.New("Hub 控制密钥缺失，拒绝重新初始化")
		}
		randKey := make([]byte, 32)
		if _, err := rand.Read(randKey); err != nil {
			return nil, err
		}
		if err := core.AtomicPrivate(keyPath, randKey); err != nil {
			return nil, err
		}
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("Hub 控制密钥长度无效")
	}

	opts := db.DefaultCloudPoolOptions()
	opts.BusyTimeoutMS = 20000
	opts.DevMode = cfg.Dev
	pool, err := db.OpenPool(dbPath, opts)
	if err != nil {
		return nil, err
	}
	if err := pool.InitHub(context.Background()); err != nil {
		_ = pool.Close()
		return nil, err
	}

	s := &Store{
		Cfg:        cfg,
		Pool:       pool,
		key:        key,
		logPath:    logPath,
		anchorPath: anchorPath,
		keyPath:    keyPath,
	}

	if _, err := os.Stat(logPath); errors.Is(err, os.ErrNotExist) {
		_, anchorErr := os.Stat(anchorPath)
		var existingUser string
		uErr := pool.ReadDB.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&existingUser)
		if anchorErr == nil || uErr == nil {
			_ = pool.Close()
			return nil, errors.New("Hub 权威记录缺失")
		}
		if err := core.AtomicPrivate(logPath, []byte{}); err != nil {
			_ = pool.Close()
			return nil, err
		}
		if err := s.writeAnchor(0, ""); err != nil {
			_ = pool.Close()
			return nil, err
		}
	}

	if err := s.Recover(); err != nil {
		_ = pool.Close()
		return nil, err
	}
	s.ready = true
	s.Prune()
	return s, nil
}

func (s *Store) Close() error {
	if s.Pool != nil {
		return s.Pool.Close()
	}
	return nil
}

func (s *Store) sign(value any) (string, error) {
	return core.HubSign(s.key, value)
}

func (s *Store) writeAnchor(seq int64, chain string) error {
	base := map[string]any{"seq": seq, "chain": chain}
	sig, err := s.sign(base)
	if err != nil {
		return err
	}
	full := map[string]any{"seq": seq, "chain": chain, "signature": sig}
	raw, err := core.CanonicalJSON(full)
	if err != nil {
		return err
	}
	return core.AtomicPrivate(s.anchorPath, raw)
}

// Recover verifies head.json and authority.jsonl chain integrity, detects tamper/rollback, and replays missing events.
func (s *Store) Recover() error {
	s.recovering = true
	defer func() { s.recovering = false }()

	rawAnchor, err := os.ReadFile(s.anchorPath)
	if err != nil {
		return errors.New("Hub 最新控制锚点缺失")
	}
	var anchor map[string]any
	if err := core.DecodeJSONUseNumber(rawAnchor, &anchor); err != nil {
		return errors.New("Hub 控制锚点无效")
	}
	anchorSig, ok := anchor["signature"].(string)
	if !ok {
		return errors.New("Hub 控制锚点无效")
	}
	delete(anchor, "signature")
	expectedAnchorSig, err := s.sign(anchor)
	if err != nil || !hmac.Equal([]byte(anchorSig), []byte(expectedAnchorSig)) {
		return errors.New("Hub 控制锚点无效")
	}
	anchorSeqNum, ok := anchor["seq"].(json.Number)
	if !ok {
		return errors.New("Hub 控制锚点无效")
	}
	anchorSeq, err := anchorSeqNum.Int64()
	if err != nil {
		return errors.New("Hub 控制锚点无效")
	}
	anchorChain, _ := anchor["chain"].(string)

	f, err := os.Open(s.logPath)
	if err != nil {
		return errors.New("Hub 权威记录缺失")
	}
	defer f.Close()

	var seq int64
	previous := ""
	matched := anchorSeq == 0

	err = s.Pool.WriteTx(context.Background(), func(tx *sql.Tx) error {
		scanner := bufio.NewScanner(f)
		// Support large authority log entries cleanly.
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var item map[string]any
			if err := core.DecodeJSONUseNumber(line, &item); err != nil {
				return errors.New("Hub 控制链损坏")
			}
			sig, ok := item["signature"].(string)
			if !ok {
				return errors.New("Hub 控制链损坏")
			}
			delete(item, "signature")
			seq++
			itemSeqNum, ok := item["seq"].(json.Number)
			if !ok {
				return errors.New("Hub 控制链损坏")
			}
			itemSeq, err := itemSeqNum.Int64()
			if err != nil || itemSeq != seq {
				return errors.New("Hub 控制链损坏")
			}
			itemPrev, _ := item["previous"].(string)
			if itemPrev != previous {
				return errors.New("Hub 控制链损坏")
			}
			expectedSig, err := s.sign(item)
			if err != nil || !hmac.Equal([]byte(sig), []byte(expectedSig)) {
				return errors.New("Hub 控制链损坏")
			}
			if seq == anchorSeq && sig == anchorChain {
				matched = true
			}
			event, ok := item["event"].(map[string]any)
			if !ok {
				return errors.New("Hub 控制链损坏")
			}
			var already int64
			err = tx.QueryRow(`SELECT seq FROM applied WHERE seq=?`, seq).Scan(&already)
			if errors.Is(err, sql.ErrNoRows) {
				if err := s.applyEvent(tx, event); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO applied VALUES(?)`, seq); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
			if err := s.recordChange(tx, event, seq); err != nil {
				return err
			}
			previous = sig
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if seq < anchorSeq || !matched {
		return errors.New("Hub 控制链已回退")
	}
	if seq > anchorSeq {
		if err := s.writeAnchor(seq, previous); err != nil {
			return err
		}
	}
	s.seq = seq
	s.chain = previous
	s.needsRecovery = false
	return nil
}

// withTx executes fn inside a serialized lock + SQLite write transaction, auto-recovering if a previous commit failed mid-way.
func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready && s.needsRecovery && !s.recovering {
		if err := s.Recover(); err != nil {
			return err
		}
	}
	err := s.Pool.WriteTx(ctx, fn)
	if err == nil {
		s.needsRecovery = false
	}
	return err
}

func (s *Store) commitEvent(tx *sql.Tx, event map[string]any) error {
	s.needsRecovery = true
	nextSeq := s.seq + 1
	val := map[string]any{
		"seq":      nextSeq,
		"previous": s.chain,
		"event":    event,
	}
	sig, err := s.sign(val)
	if err != nil {
		return err
	}
	entry := map[string]any{
		"seq":       nextSeq,
		"previous":  s.chain,
		"event":     event,
		"signature": sig,
	}
	raw, err := core.CanonicalJSON(entry)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := s.writeAnchor(nextSeq, sig); err != nil {
		return err
	}
	s.seq = nextSeq
	s.chain = sig
	if err := s.applyEvent(tx, event); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO applied VALUES(?)`, s.seq); err != nil {
		return err
	}
	return s.recordChange(tx, event, s.seq)
}

func (s *Store) recordChange(tx *sql.Tx, event map[string]any, seq int64) error {
	if event["type"] != "file" {
		return nil
	}
	r, ok := event["row"].(map[string]any)
	if !ok {
		return errors.New("Hub file event row invalid")
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO changes VALUES(?,?,?,?,?)`,
		seq, r["space_id"], r["path"], r["hash"], mustInt64(r["size"]))
	return err
}

func (s *Store) applyEvent(tx *sql.Tx, event map[string]any) error {
	kind, _ := event["type"].(string)
	r, ok := event["row"].(map[string]any)
	if !ok {
		return errors.New("Hub event row invalid")
	}
	switch kind {
	case "user":
		_, err := tx.Exec(`INSERT INTO users VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET active=excluded.active,password_hash=excluded.password_hash`,
			r["id"], r["email"], r["password_hash"], mustInt64(r["active"]))
		return err
	case "space":
		_, err := tx.Exec(`INSERT OR IGNORE INTO spaces VALUES(?,?,?,0)`, r["id"], r["user_id"], r["created"])
		return err
	case "device":
		_, err := tx.Exec(`INSERT INTO devices VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET active=excluded.active,generation=excluded.generation`,
			r["id"], r["user_id"], r["space_id"], r["name"], r["hash"], mustInt64(r["active"]), mustInt64(r["generation"]))
		return err
	case "file":
		_, err := tx.Exec(`INSERT INTO files VALUES(?,?,?,?,?) ON CONFLICT(space_id,path) DO UPDATE SET hash=excluded.hash,size=excluded.size,sequence=excluded.sequence`,
			r["space_id"], r["path"], r["hash"], mustInt64(r["size"]), mustInt64(r["sequence"]))
		return err
	case "delete":
		id := r["id"]
		if _, err := tx.Exec(`UPDATE spaces SET deleted=1 WHERE id=?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE devices SET active=0 WHERE space_id=?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM files WHERE space_id=?`, id)
		return err
	case "grant_used":
		id := r["id"]
		if _, err := tx.Exec(`INSERT OR IGNORE INTO consumed_grants VALUES(?)`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE grants SET used=1 WHERE id=?`, id)
		return err
	case "bind":
		devRow, _ := r["device"].(map[string]any)
		if err := s.applyEvent(tx, map[string]any{"type": "device", "row": devRow}); err != nil {
			return err
		}
		return s.applyEvent(tx, map[string]any{"type": "grant_used", "row": map[string]any{"id": r["grant"]}})
	case "cursor":
		_, err := tx.Exec(`INSERT INTO device_cursors VALUES(?,?) ON CONFLICT(device_id) DO UPDATE SET cursor=max(cursor,excluded.cursor)`,
			r["device_id"], mustInt64(r["cursor"]))
		return err
	case "disable_user":
		id := r["id"]
		if _, err := tx.Exec(`UPDATE users SET active=0 WHERE id=?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id=?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE devices SET active=0,generation=generation+1 WHERE user_id=?`, id)
		return err
	default:
		return errors.New("不支持的 Hub 控制事件")
	}
}

// Prune deletes unreferenced 64-hex ciphertext files in control/objects/.
func (s *Store) Prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.Pool.ReadDB.Query(`SELECT hash FROM files`)
	if err != nil {
		return
	}
	live := make(map[string]struct{})
	for rows.Next() {
		var h string
		if rows.Scan(&h) == nil {
			live[h] = struct{}{}
		}
	}
	_ = rows.Close()

	folder := filepath.Join(s.Cfg.ControlDir, "objects")
	entries, err := os.ReadDir(folder)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || len(entry.Name()) != 64 {
			continue
		}
		if _, ok := live[entry.Name()]; !ok {
			_ = os.Remove(filepath.Join(folder, entry.Name()))
		}
	}
}

// CreateUser registers a new active Hub user.
func (s *Store) CreateUser(ctx context.Context, email, password string) (string, error) {
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return "", err
	}
	pwHash, err := core.Argon2Hash(password)
	if err != nil {
		return "", err
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		return s.commitEvent(tx, map[string]any{
			"type": "user",
			"row": map[string]any{
				"id":            ident,
				"email":         normEmail,
				"password_hash": pwHash,
				"active":        1,
			},
		})
	})
	if err != nil {
		return "", err
	}
	return ident, nil
}

// DisableUser disables a Hub user and revokes all sessions and bound devices.
func (s *Store) DisableUser(ctx context.Context, email string) (map[string]any, error) {
	normEmail, err := core.NormalizeEmail(email)
	if err != nil {
		return nil, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var id string
		var active int
		err := tx.QueryRow(`SELECT id,active FROM users WHERE email=?`, normEmail).Scan(&id, &active)
		if errors.Is(err, sql.ErrNoRows) {
			return &HubError{Code: "MISSING", Status: 404}
		}
		if err != nil {
			return err
		}
		if active != 0 {
			return s.commitEvent(tx, map[string]any{
				"type": "disable_user",
				"row":  map[string]any{"id": id},
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"disabled": true, "sessions_revoked": true, "devices_revoked": true}, nil
}

// Stats returns Hub status summary for CLI `status`.
func (s *Store) Stats(ctx context.Context) (users int, spaces int, err error) {
	if err = s.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
		return 0, 0, err
	}
	if err = s.Pool.ReadDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM spaces WHERE deleted=0`).Scan(&spaces); err != nil {
		return 0, 0, err
	}
	return users, spaces, nil
}

func (s *Store) throttle(tx *sql.Tx, key string, maxCount int) error {
	if maxCount <= 0 {
		maxCount = 20
	}
	h := core.DigestString(key)
	nowSec := float64(time.Now().UnixNano()) / 1e9
	var start float64
	var count int
	err := tx.QueryRow(`SELECT start,count FROM limits WHERE key=?`, h).Scan(&start, &count)
	if err == nil && nowSec-start < 300 && count >= maxCount {
		return &HubError{Code: "RATE_LIMIT", Status: 429}
	}
	_, err = tx.Exec(`INSERT INTO limits VALUES(?,?,1) ON CONFLICT(key) DO UPDATE SET
		count=CASE WHEN excluded.start-start<300 THEN count+1 ELSE 1 END,
		start=CASE WHEN excluded.start-start<300 THEN start ELSE excluded.start END`, h, nowSec)
	return err
}

func (s *Store) authenticate(tx *sql.Tx, rawToken, space string, requireDevice bool) (Actor, error) {
	h := core.DigestString(rawToken)
	var dID, dUserID, dSpaceID, dName string
	var dActive, dGen, uActive, sDeleted int
	err := tx.QueryRow(`SELECT d.id,d.user_id,d.space_id,d.name,d.active,d.generation,u.active,s.deleted
		FROM devices d JOIN users u ON u.id=d.user_id JOIN spaces s ON s.id=d.space_id WHERE d.hash=?`, h).
		Scan(&dID, &dUserID, &dSpaceID, &dName, &dActive, &dGen, &uActive, &sDeleted)
	if err == nil {
		if !requireDevice {
			return Actor{}, &HubError{Code: "ACCOUNT_SESSION_REQUIRED", Status: 401}
		}
		if dActive == 0 || uActive == 0 || sDeleted != 0 || (space != "" && dSpaceID != space) {
			return Actor{}, &HubError{Code: "REVOKED", Status: 403}
		}
		return Actor{
			ID:         dID,
			UserID:     dUserID,
			SpaceID:    dSpaceID,
			DeviceName: dName,
			Active:     dActive,
			Generation: dGen,
			IsDevice:   true,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Actor{}, err
	}
	if requireDevice {
		return Actor{}, &HubError{Code: "AUTH", Status: 401}
	}

	var uID, uEmail string
	nowISO := core.StampUTC(time.Now().UTC())
	err = tx.QueryRow(`SELECT u.id,u.email FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.hash=? AND s.expires>? AND u.active=1`, h, nowISO).Scan(&uID, &uEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return Actor{}, &HubError{Code: "AUTH", Status: 401}
	}
	if err != nil {
		return Actor{}, err
	}
	return Actor{ID: uID, UserID: uID, Email: uEmail, Active: 1}, nil
}

func randomToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func mustInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case json.Number:
		i, _ := x.Int64()
		return i
	default:
		return 0
	}
}
