package upgrades

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

// State implements an append-only HMAC-chained journal (history.jsonl) and independent
// signed anchor (anchor.json) compatible with backend/upgrades/state.py.
type State struct {
	Folder string
	Key    []byte
	Path   string
	Head   string

	mu          sync.Mutex
	seq         int
	chain       string
	values      map[string]any
	reloadToken diskToken
	hasToken    bool
}

type diskToken struct {
	anchorBytes string
	mtimeNS     int64
	size        int64
}

// NewState opens or initializes an upgrade state directory, verifying the HMAC chain immediately.
func NewState(folder string, key []byte) (*State, error) {
	if len(key) == 0 {
		return nil, errors.New("升级状态密钥不能为空")
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	s := &State{
		Folder: folder,
		Key:    append([]byte(nil), key...),
		Path:   filepath.Join(folder, "history.jsonl"),
		Head:   filepath.Join(folder, "anchor.json"),
		values: map[string]any{},
	}
	lock, err := s.acquireJournalLock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Release() }()

	_, histErr := os.Stat(s.Path)
	_, headErr := os.Stat(s.Head)
	if errors.Is(histErr, os.ErrNotExist) {
		if headErr == nil {
			return nil, errors.New("升级状态记录缺失，拒绝重建")
		}
		if err := core.AtomicPrivate(s.Path, []byte{}); err != nil {
			return nil, err
		}
		if err := s.writeAnchor(0, ""); err != nil {
			return nil, err
		}
	}
	if err := s.reloadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *State) acquireJournalLock() (*core.ProcessLock, error) {
	return core.AcquireProcessLock(filepath.Join(s.Folder, "state.lock"), true, 8*time.Second)
}

func (s *State) sign(value any) (string, error) {
	return core.HubSign(s.Key, value)
}

func (s *State) writeAnchor(seq int, chain string) error {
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
	return core.AtomicPrivate(s.Head, raw)
}

func (s *State) currentDiskToken() (diskToken, []byte, error) {
	headBytes, err := os.ReadFile(s.Head)
	if err != nil {
		return diskToken{}, nil, err
	}
	st, err := os.Stat(s.Path)
	if err != nil {
		return diskToken{}, nil, err
	}
	return diskToken{
		anchorBytes: string(headBytes),
		mtimeNS:     st.ModTime().UnixNano(),
		size:        st.Size(),
	}, headBytes, nil
}

func (s *State) reloadLocked() error {
	if _, err := os.Stat(s.Head); err != nil {
		return errors.New("升级状态锚点缺失")
	}
	tok, headBytes, err := s.currentDiskToken()
	if err != nil {
		return err
	}
	if s.hasToken && s.reloadToken == tok {
		return nil
	}

	var anchor map[string]any
	if err := core.DecodeJSONUseNumber(headBytes, &anchor); err != nil {
		return errors.New("升级锚点签名无效")
	}
	sig, ok := anchor["signature"].(string)
	if !ok {
		return errors.New("升级锚点签名无效")
	}
	delete(anchor, "signature")
	expectedAnchorSig, err := s.sign(anchor)
	if err != nil || !hmac.Equal([]byte(sig), []byte(expectedAnchorSig)) {
		return errors.New("升级锚点签名无效")
	}
	anchorSeq, okSeq := asStrictInt(anchor["seq"])
	anchorChain, okChain := anchor["chain"].(string)
	if !okSeq || !okChain {
		return errors.New("升级锚点签名无效")
	}

	f, err := os.Open(s.Path)
	if err != nil {
		return err
	}
	reader := bufio.NewReader(f)
	seq := 0
	chain := ""
	matched := anchorSeq == 0 && anchorChain == ""
	values := map[string]any{}
	var validBytes int64
	incomplete := false

	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if !bytes.HasSuffix(line, []byte{'\n'}) {
			// Uncommitted trailing line without newline — only cleaned if anchor already matched.
			incomplete = true
			break
		}
		var row map[string]any
		if err := core.DecodeJSONUseNumber(bytes.TrimRight(line, "\r\n"), &row); err != nil {
			_ = f.Close()
			return errors.New("升级状态链损坏")
		}
		rowSig, ok := row["signature"].(string)
		if !ok {
			_ = f.Close()
			return errors.New("升级状态链损坏")
		}
		delete(row, "signature")
		seq++
		rowSeq, okRowSeq := asStrictInt(row["seq"])
		rowPrev, okRowPrev := row["previous"].(string)
		slot, okSlot := row["slot"].(string)
		expectedRowSig, signErr := s.sign(row)
		if !okRowSeq || !okRowPrev || !okSlot || rowSeq != seq || rowPrev != chain || signErr != nil || !hmac.Equal([]byte(rowSig), []byte(expectedRowSig)) {
			_ = f.Close()
			return errors.New("升级状态链损坏")
		}
		chain = rowSig
		cloned, err := deepCloneJSON(row["value"])
		if err != nil {
			_ = f.Close()
			return err
		}
		values[slot] = cloned
		if seq == anchorSeq && chain == anchorChain {
			matched = true
		}
		validBytes += int64(len(line))
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = f.Close()
			return readErr
		}
	}
	_ = f.Close()

	if seq < anchorSeq || !matched {
		return errors.New("升级状态被回退")
	}
	if incomplete {
		tf, err := os.OpenFile(s.Path, os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := tf.Truncate(validBytes); err != nil {
			_ = tf.Close()
			return err
		}
		if err := tf.Sync(); err != nil {
			_ = tf.Close()
			return err
		}
		if err := tf.Close(); err != nil {
			return err
		}
	}
	if seq > anchorSeq {
		if err := s.writeAnchor(seq, chain); err != nil {
			return err
		}
	}
	s.seq = seq
	s.chain = chain
	s.values = values
	if tok2, _, err := s.currentDiskToken(); err == nil {
		s.reloadToken = tok2
		s.hasToken = true
	} else {
		s.hasToken = false
	}
	return nil
}

// Get returns a deep copy of slot, or (nil, false, nil) if unset.
func (s *State) Get(slot string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, err := s.acquireJournalLock()
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = lock.Release() }()
	if err := s.reloadLocked(); err != nil {
		return nil, false, err
	}
	v, ok := s.values[slot]
	if !ok {
		return nil, false, nil
	}
	cp, err := deepCloneJSON(v)
	return cp, true, err
}

// Prefixed returns a deep copy of all slots whose key starts with prefix.
func (s *State) Prefixed(prefix string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, err := s.acquireJournalLock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Release() }()
	if err := s.reloadLocked(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for k, v := range s.values {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			cp, err := deepCloneJSON(v)
			if err != nil {
				return nil, err
			}
			out[k] = cp
		}
	}
	return out, nil
}

// Put appends a signed record for slot if the normalized value changed, then advances anchor.json.
func (s *State) Put(slot string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, err := s.acquireJournalLock()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	incoming, err := deepCloneJSON(value)
	if err != nil {
		return err
	}
	if prev, ok := s.values[slot]; ok && reflect.DeepEqual(prev, incoming) {
		return nil
	}
	nextSeq := s.seq + 1
	row := map[string]any{
		"seq":      nextSeq,
		"previous": s.chain,
		"slot":     slot,
		"value":    incoming,
	}
	sig, err := s.sign(row)
	if err != nil {
		return err
	}
	fullRow := map[string]any{
		"seq":       nextSeq,
		"previous":  s.chain,
		"slot":      slot,
		"value":     incoming,
		"signature": sig,
	}
	line, err := core.CanonicalJSON(fullRow)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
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
	s.values[slot] = incoming
	if tok2, _, err := s.currentDiskToken(); err == nil {
		s.reloadToken = tok2
		s.hasToken = true
	} else {
		s.hasToken = false
	}
	return nil
}

func deepCloneJSON(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := core.CanonicalJSON(v)
	if err != nil {
		return nil, fmt.Errorf("canonical clone: %w", err)
	}
	var out any
	if err := core.DecodeJSONUseNumber(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
