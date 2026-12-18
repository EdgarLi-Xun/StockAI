package hub

import (
	"bytes"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
)

// Server wraps Store and exposes all 14 StockAI Sync Hub HTTP endpoints.
type Server struct {
	Store *Store
	mux   *http.ServeMux
}

// NewServer constructs an http.Handler implementing the complete Hub v1 protocol.
func NewServer(store *Store) *Server {
	s := &Server{Store: store, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)
	s.mux.HandleFunc("POST /v1/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /v1/spaces", s.handleCreateSpace)
	s.mux.HandleFunc("GET /v1/spaces/{space}/status", s.handleSpaceStatus)
	s.mux.HandleFunc("GET /v1/spaces/{space}/files/{path...}", s.handleReadFile)
	s.mux.HandleFunc("PUT /v1/spaces/{space}/files/{path...}", s.handlePutFile)
	s.mux.HandleFunc("GET /v1/spaces/{space}/changes", s.handleChanges)
	s.mux.HandleFunc("POST /v1/spaces/{space}/changes/ack", s.handleAck)
	s.mux.HandleFunc("POST /v1/spaces/{space}/grants", s.handleCreateGrant)
	s.mux.HandleFunc("POST /v1/spaces/{space}/grants/{ident}", s.handleFinalizeGrant)
	s.mux.HandleFunc("POST /v1/bind/challenge", s.handleBindChallenge)
	s.mux.HandleFunc("POST /v1/bind", s.handleBind)
	s.mux.HandleFunc("POST /v1/spaces/{space}/devices/{device}/revoke", s.handleRevokeDevice)
	s.mux.HandleFunc("DELETE /v1/spaces/{space}", s.handleDeleteSpace)
	return s
}

// ServeHTTP applies the Hub security & maintenance middleware before routing.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	maintPath := filepath.Join(s.Store.Cfg.ControlDir, "upgrades", "maintenance")
	if b, err := os.ReadFile(maintPath); err == nil && bytes.Equal(b, []byte("1")) && r.URL.Path != "/v1/health" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"code": "MAINTENANCE"})
		return
	}
	if r.ContentLength > MaxObject*2 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"code": "STORAGE_FULL"})
		return
	}
	if !s.Store.Cfg.Dev && r.TLS == nil && !s.Store.Cfg.BehindTLSProxy {
		writeJSON(w, http.StatusForbidden, map[string]any{"code": "HTTPS_REQUIRED"})
		return
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"component": "hub",
		"version":   Version,
		"api":       1,
		"protocol":  1,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeInvalid(w)
		return
	}
	host := clientHost(r)
	if err := s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		return s.Store.throttle(tx, "login:"+host, 20)
	}); err != nil {
		writeError(w, err)
		return
	}

	emailStr, _ := body["email"].(string)
	passwordStr, _ := body["password"].(string)
	normEmail, err := core.NormalizeEmail(emailStr)
	if err != nil {
		writeInvalid(w)
		return
	}

	var token string
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		var id, pwHash string
		var active int
		err := tx.QueryRow(`SELECT id,password_hash,active FROM users WHERE email=?`, normEmail).Scan(&id, &pwHash, &active)
		if errors.Is(err, sql.ErrNoRows) || active == 0 || !core.Argon2Verify(pwHash, passwordStr) {
			return &HubError{Code: "AUTH", Status: http.StatusUnauthorized}
		}
		if err != nil {
			return err
		}
		tok, err := randomToken(48)
		if err != nil {
			return err
		}
		expires := core.StampUTC(time.Now().UTC().Add(8 * time.Hour))
		if _, err := tx.Exec(`INSERT INTO sessions VALUES(?,?,?)`, core.DigestString(tok), id, expires); err != nil {
			return err
		}
		token = tok
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expires_seconds": 28800})
}

func (s *Server) handleCreateSpace(w http.ResponseWriter, r *http.Request) {
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeInvalid(w)
		return
	}
	name, _ := body["name"].(string)
	if name == "" {
		name = "新设备"
	}
	name = truncateRunes(name, 80)

	var spaceID, devID, devSecret string
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, "", false)
		if err != nil {
			return err
		}
		spaceID = strings.ReplaceAll(uuid.NewString(), "-", "")
		devID = strings.ReplaceAll(uuid.NewString(), "-", "")
		devSecret, err = randomToken(48)
		if err != nil {
			return err
		}
		if err := s.Store.commitEvent(tx, map[string]any{
			"type": "space",
			"row": map[string]any{
				"id":      spaceID,
				"user_id": actor.UserID,
				"created": core.StampUTC(time.Now().UTC()),
			},
		}); err != nil {
			return err
		}
		return s.Store.commitEvent(tx, map[string]any{
			"type": "device",
			"row": map[string]any{
				"id":         devID,
				"user_id":    actor.UserID,
				"space_id":   spaceID,
				"name":       name,
				"hash":       core.DigestString(devSecret),
				"active":     1,
				"generation": 1,
			},
		})
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"space_id":  spaceID,
		"device_id": devID,
		"token":     devSecret,
	})
}

func (s *Server) handleSpaceStatus(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var totalSize int64
	devices := make([]map[string]any, 0)
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := s.Store.authenticate(tx, tok, space, true); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT coalesce(sum(size),0) FROM files WHERE space_id=?`, space).Scan(&totalSize); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT id,name,active,generation FROM devices WHERE space_id=?`, space)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			var active, gen int
			if err := rows.Scan(&id, &name, &active, &gen); err != nil {
				return err
			}
			devices = append(devices, map[string]any{
				"id": id, "name": name, "active": active, "generation": gen,
			})
		}
		return rows.Err()
	})
	if err != nil {
		writeError(w, err)
		return
	}
	avail := s.Store.Cfg.MaxSpaceBytes - totalSize
	if avail < 0 {
		avail = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"protocol":          1,
		"conditional_write": true,
		"available_bytes":   avail,
		"devices":           devices,
	})
}

func (s *Server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	relPath := r.PathValue("path")
	if err := SafePath(relPath); err != nil {
		writeError(w, err)
		return
	}
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var hash string
	var data []byte
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := s.Store.authenticate(tx, tok, space, true); err != nil {
			return err
		}
		err := tx.QueryRow(`SELECT hash FROM files WHERE space_id=? AND path=?`, space, relPath).Scan(&hash)
		if errors.Is(err, sql.ErrNoRows) {
			return &HubError{Code: "MISSING", Status: http.StatusNotFound}
		}
		if err != nil {
			return err
		}
		objPath := filepath.Join(s.Store.Cfg.ControlDir, "objects", hash)
		b, err := os.ReadFile(objPath)
		if err != nil {
			return &HubError{Code: "CORRUPT", Status: http.StatusServiceUnavailable}
		}
		gotHash, err := core.Digest(b)
		if err != nil || gotHash != hash {
			return &HubError{Code: "CORRUPT", Status: http.StatusServiceUnavailable}
		}
		data = b
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", `"`+hash+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handlePutFile(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	relPath := r.PathValue("path")
	if err := SafePath(relPath); err != nil {
		writeError(w, err)
		return
	}
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	// Pre-flight auth check before reading large body.
	if err := s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		_, err := s.Store.authenticate(tx, tok, space, true)
		return err
	}); err != nil {
		writeError(w, err)
		return
	}

	limited := io.LimitReader(r.Body, MaxObject*2+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		writeInvalid(w)
		return
	}
	if len(body) > MaxObject*2 {
		writeError(w, &HubError{Code: "STORAGE_FULL", Status: http.StatusRequestEntityTooLarge})
		return
	}
	contentHash, err := core.Digest(body)
	if err != nil {
		writeInvalid(w)
		return
	}

	ifNoneMatch := r.Header.Get("If-None-Match")
	ifMatch := r.Header.Get("If-Match")
	existed := false

	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := s.Store.authenticate(tx, tok, space, true); err != nil {
			return err
		}
		var oldHash string
		var oldSize, oldSeq int64
		err := tx.QueryRow(`SELECT hash,size,sequence FROM files WHERE space_id=? AND path=?`, space, relPath).
			Scan(&oldHash, &oldSize, &oldSeq)
		if err == nil {
			existed = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		if ifNoneMatch == "*" {
			if existed {
				return &HubError{Code: "CONFLICT", Status: http.StatusPreconditionFailed}
			}
		} else if !existed || ifMatch != `"`+oldHash+`"` {
			return &HubError{Code: "CONFLICT", Status: http.StatusPreconditionFailed}
		}
		if relPath != "head.bin" && existed {
			return &HubError{Code: "IMMUTABLE", Status: http.StatusConflict}
		}

		var totalSize int64
		if err := tx.QueryRow(`SELECT coalesce(sum(size),0) FROM files WHERE space_id=?`, space).Scan(&totalSize); err != nil {
			return err
		}
		nextTotal := totalSize - oldSize + int64(len(body))
		if nextTotal > s.Store.Cfg.MaxSpaceBytes {
			return &HubError{Code: "STORAGE_FULL", Status: http.StatusInsufficientStorage}
		}

		target := filepath.Join(s.Store.Cfg.ControlDir, "objects", contentHash)
		if _, statErr := os.Stat(target); errors.Is(statErr, os.ErrNotExist) {
			if err := core.AtomicPrivate(target, body); err != nil {
				return err
			}
		}
		nextSeq := int64(1)
		if existed {
			nextSeq = oldSeq + 1
		}
		return s.Store.commitEvent(tx, map[string]any{
			"type": "file",
			"row": map[string]any{
				"space_id": space,
				"path":     relPath,
				"hash":     contentHash,
				"size":     len(body),
				"sequence": nextSeq,
			},
		})
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", `"`+contentHash+`"`)
	if existed {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	cursor := int64(0)
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, &HubError{Code: "INVALID_CURSOR", Status: http.StatusBadRequest})
			return
		}
		cursor = v
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, &HubError{Code: "INVALID_CURSOR", Status: http.StatusBadRequest})
			return
		}
		limit = v
	}
	if cursor < 0 || limit < 1 || limit > 200 {
		writeError(w, &HubError{Code: "INVALID_CURSOR", Status: http.StatusBadRequest})
		return
	}

	items := make([]map[string]any, 0)
	hasMore := false
	nextCursor := cursor
	var acked int64

	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, space, true)
		if err != nil {
			return err
		}
		snapshot := s.Store.seq
		if cursor > snapshot {
			return &HubError{Code: "ROLLBACK", Status: http.StatusConflict}
		}
		rows, err := tx.Query(`SELECT seq,path,hash,size FROM changes WHERE space_id=? AND seq>? AND seq<=? ORDER BY seq LIMIT ?`,
			space, cursor, snapshot, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq, size int64
			var path, hash string
			if err := rows.Scan(&seq, &path, &hash, &size); err != nil {
				return err
			}
			items = append(items, map[string]any{"seq": seq, "path": path, "hash": hash, "size": size})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(items) > limit {
			hasMore = true
			items = items[:limit]
		}
		if len(items) > 0 {
			nextCursor = items[len(items)-1]["seq"].(int64)
		}
		_ = tx.QueryRow(`SELECT cursor FROM device_cursors WHERE device_id=?`, actor.ID).Scan(&acked)
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"protocol":     1,
		"cursor":       cursor,
		"next_cursor":  nextCursor,
		"has_more":     hasMore,
		"items":        items,
		"acknowledged": acked,
	})
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeInvalid(w)
		return
	}
	curNum, ok := body["cursor"].(json.Number)
	if !ok {
		writeError(w, &HubError{Code: "INVALID_CURSOR", Status: http.StatusBadRequest})
		return
	}
	cursor, err := curNum.Int64()
	if err != nil || cursor < 0 {
		writeError(w, &HubError{Code: "INVALID_CURSOR", Status: http.StatusBadRequest})
		return
	}
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, space, true)
		if err != nil {
			return err
		}
		if cursor > s.Store.seq {
			return &HubError{Code: "ROLLBACK", Status: http.StatusConflict}
		}
		var prev int64
		prevErr := tx.QueryRow(`SELECT cursor FROM device_cursors WHERE device_id=?`, actor.ID).Scan(&prev)
		if errors.Is(prevErr, sql.ErrNoRows) || cursor > prev {
			return s.Store.commitEvent(tx, map[string]any{
				"type": "cursor",
				"row":  map[string]any{"device_id": actor.ID, "cursor": cursor},
			})
		}
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"acknowledged": cursor})
}

func (s *Server) handleCreateGrant(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var ident, code, nonce, expires string
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, space, true)
		if err != nil {
			return err
		}
		ident = strings.ReplaceAll(uuid.NewString(), "-", "")
		code, err = randomToken(24)
		if err != nil {
			return err
		}
		nonce, err = randomToken(32)
		if err != nil {
			return err
		}
		expires = core.StampUTC(time.Now().UTC().Add(10 * time.Minute))
		_, err = tx.Exec(`INSERT INTO grants VALUES(?,?,?,?,?,NULL,?,0)`,
			ident, space, actor.UserID, core.DigestString(code), core.DigestString(nonce), expires)
		return err
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": ident, "code": code, "nonce": nonce, "expires": expires,
	})
}

func (s *Server) handleFinalizeGrant(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	ident := r.PathValue("ident")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeInvalid(w)
		return
	}
	chal, ok := body["challenge"].(string)
	if !ok || len(chal) > 8192 {
		writeError(w, &HubError{Code: "INVALID_INPUT", Status: http.StatusBadRequest})
		return
	}
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, space, true)
		if err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE grants SET challenge=? WHERE id=? AND space_id=? AND user_id=? AND used=0 AND expires>?`,
			chal, ident, space, actor.UserID, core.StampUTC(time.Now().UTC()))
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return &HubError{Code: "GRANT_EXPIRED", Status: http.StatusConflict}
		}
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ready": true})
}

func (s *Server) handleBindChallenge(w http.ResponseWriter, r *http.Request) {
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeInvalid(w)
		return
	}
	code, _ := body["code"].(string)
	var id, spaceID, chal string
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, "", false)
		if err != nil {
			return err
		}
		var chalNull sql.NullString
		err = tx.QueryRow(`SELECT id,space_id,challenge FROM grants
			WHERE code_hash=? AND user_id=? AND used=0 AND expires>? AND id NOT IN (SELECT id FROM consumed_grants)`,
			core.DigestString(code), actor.UserID, core.StampUTC(time.Now().UTC())).Scan(&id, &spaceID, &chalNull)
		if errors.Is(err, sql.ErrNoRows) || !chalNull.Valid || chalNull.String == "" {
			return &HubError{Code: "GRANT_EXPIRED", Status: http.StatusConflict}
		}
		if err != nil {
			return err
		}
		chal = chalNull.String
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "space_id": spaceID, "challenge": chal})
}

func (s *Server) handleBind(w http.ResponseWriter, r *http.Request) {
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeInvalid(w)
		return
	}
	host := clientHost(r)
	if err := s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		return s.Store.throttle(tx, "bind:"+host, 20)
	}); err != nil {
		writeError(w, err)
		return
	}

	code, _ := body["code"].(string)
	proof, _ := body["proof"].(string)
	name, _ := body["name"].(string)
	if name == "" {
		name = "新设备"
	}
	name = truncateRunes(name, 80)

	var spaceID, devID, devSecret string
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, "", false)
		if err != nil {
			return err
		}
		var grantID, nonceHash string
		err = tx.QueryRow(`SELECT id,space_id,nonce_hash FROM grants
			WHERE code_hash=? AND user_id=? AND used=0 AND expires>? AND id NOT IN (SELECT id FROM consumed_grants)`,
			core.DigestString(code), actor.UserID, core.StampUTC(time.Now().UTC())).Scan(&grantID, &spaceID, &nonceHash)
		if errors.Is(err, sql.ErrNoRows) || !hmac.Equal([]byte(nonceHash), []byte(core.DigestString(proof))) {
			return &HubError{Code: "KEY_PROOF_REQUIRED", Status: http.StatusForbidden}
		}
		if err != nil {
			return err
		}
		devSecret, err = randomToken(48)
		if err != nil {
			return err
		}
		devID = strings.ReplaceAll(uuid.NewString(), "-", "")
		return s.Store.commitEvent(tx, map[string]any{
			"type": "bind",
			"row": map[string]any{
				"device": map[string]any{
					"id":         devID,
					"user_id":    actor.UserID,
					"space_id":   spaceID,
					"name":       name,
					"hash":       core.DigestString(devSecret),
					"active":     1,
					"generation": 1,
				},
				"grant": grantID,
			},
		})
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"space_id":  spaceID,
		"device_id": devID,
		"token":     devSecret,
	})
}

func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	devID := r.PathValue("device")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		actor, err := s.Store.authenticate(tx, tok, space, true)
		if err != nil {
			return err
		}
		var id, uid, sid, name, hash string
		var gen int
		err = tx.QueryRow(`SELECT id,user_id,space_id,name,hash,generation FROM devices WHERE id=? AND space_id=? AND user_id=?`,
			devID, space, actor.UserID).Scan(&id, &uid, &sid, &name, &hash, &gen)
		if errors.Is(err, sql.ErrNoRows) {
			return &HubError{Code: "MISSING", Status: http.StatusNotFound}
		}
		if err != nil {
			return err
		}
		return s.Store.commitEvent(tx, map[string]any{
			"type": "device",
			"row": map[string]any{
				"id":         id,
				"user_id":    uid,
				"space_id":   sid,
				"name":       name,
				"hash":       hash,
				"active":     0,
				"generation": gen + 1,
			},
		})
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

func (s *Server) handleDeleteSpace(w http.ResponseWriter, r *http.Request) {
	space := r.PathValue("space")
	tok, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	err = s.Store.withTx(r.Context(), func(tx *sql.Tx) error {
		var deleted int
		err := tx.QueryRow(`SELECT s.deleted FROM devices d JOIN spaces s ON s.id=d.space_id WHERE d.hash=? AND d.space_id=?`,
			core.DigestString(tok), space).Scan(&deleted)
		if err == nil && deleted != 0 {
			return nil
		}
		if _, err := s.Store.authenticate(tx, tok, space, true); err != nil {
			return err
		}
		return s.Store.commitEvent(tx, map[string]any{
			"type": "delete",
			"row":  map[string]any{"id": space},
		})
	})
	if err != nil {
		writeError(w, err)
		return
	}
	s.Store.Prune()
	writeJSON(w, http.StatusOK, map[string]any{
		"access_revoked":   true,
		"cleanup":          "business_ciphertexts_removed",
		"deleted":          true,
		"control_retained": true,
	})
}

func bearerToken(r *http.Request) (string, error) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", &HubError{Code: "AUTH", Status: http.StatusUnauthorized}
	}
	return h[7:], nil
}

func decodeJSONBody(r *http.Request, dst *map[string]any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		*dst = map[string]any{}
		return nil
	}
	return core.DecodeJSONUseNumber(raw, dst)
}

func clientHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func truncateRunes(s string, maxLen int) string {
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	return string(rs[:maxLen])
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	b, err := core.CompactJSON(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, err error) {
	var he *HubError
	if errors.As(err, &he) {
		status := he.Status
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"code":   he.Code,
			"detail": "Hub 请求未完成：" + he.Code,
		})
		return
	}
	writeInvalid(w)
}

func writeInvalid(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"code":   "INVALID_INPUT",
		"detail": "输入未通过校验",
	})
}
