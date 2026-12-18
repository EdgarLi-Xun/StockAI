package sync

import (
	"context"
	"errors"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

// Anchor tracks the highest verified head sequence and hash for rollback detection.
type Anchor struct {
	Sequence int64  `json:"sequence"`
	Hash     string `json:"hash"`
}

// EmptyHead builds the initial sequence-0 manifest matching backend/sync/heads.py empty().
func EmptyHead(space, device, name string) map[string]any {
	return map[string]any{
		"protocol": 1,
		"schema":   1,
		"space":    space,
		"sequence": int64(0),
		"previous": nil,
		"devices": map[string]any{
			device: map[string]any{
				"name":       name,
				"generation": int64(1),
				"revoked":    false,
				"ack":        int64(0),
			},
		},
		"objects":     map[string]any{},
		"tombstones":  map[string]any{},
		"usage":       map[string]any{},
		"limits":      map[string]any{"daily": nil, "monthly": nil},
		"accounts":    map[string]any{},
		"executor":    map[string]any{"device": device, "generation": int64(1)},
		"receipts":    map[string]any{},
		"deleted":     false,
		"key_version": int64(1),
	}
}

// ValidateHead validates manifest invariants and monotonic transition rules against previous.
func ValidateHead(head map[string]any, space string, previous map[string]any) error {
	if p, ok := intField(head["protocol"]); !ok || p != 1 {
		return NewSyncError("INCOMPATIBLE", "")
	}
	if s, ok := intField(head["schema"]); !ok || s != 1 {
		return NewSyncError("INCOMPATIBLE", "")
	}
	seq, ok := intField(head["sequence"])
	if head["space"] != space || !ok || seq < 0 {
		return NewSyncError("CORRUPT", "")
	}
	for _, field := range []string{"objects", "tombstones", "usage", "devices", "accounts", "receipts"} {
		if _, ok := head[field].(map[string]any); !ok {
			return NewSyncError("CORRUPT", "")
		}
	}
	limits, ok := head["limits"].(map[string]any)
	if !ok {
		return NewSyncError("CORRUPT", "")
	}
	for _, field := range []string{"daily", "monthly"} {
		if v := limits[field]; v != nil {
			if n, ok := intField(v); !ok || n < 0 {
				return NewSyncError("CORRUPT", "")
			}
		}
	}
	if previous != nil {
		prevSeq, _ := intField(previous["sequence"])
		prevDigest, err := core.Digest(previous)
		if err != nil || seq != prevSeq+1 || head["previous"] != prevDigest {
			return NewSyncError("ROLLBACK", "")
		}
		for _, field := range []string{"tombstones", "usage", "receipts"} {
			pm, _ := previous[field].(map[string]any)
			hm, _ := head[field].(map[string]any)
			for k := range pm {
				if _, exists := hm[k]; !exists {
					return NewSyncError("ROLLBACK", "共享删除、用量或执行记录被回退")
				}
			}
		}
		prevUsage, _ := previous["usage"].(map[string]any)
		curUsage, _ := head["usage"].(map[string]any)
		for ident, rawBefore := range prevUsage {
			before, _ := rawBefore.(map[string]any)
			after, _ := curUsage[ident].(map[string]any)
			bState, _ := before["state"].(string)
			aState, _ := after["state"].(string)
			if bState != "reserved" && bState != "released" {
				if aState == "reserved" || aState == "released" || before["day"] != after["day"] || before["month"] != after["month"] {
					return NewSyncError("ROLLBACK", "")
				}
			}
		}
		prevDevs, _ := previous["devices"].(map[string]any)
		curDevs, _ := head["devices"].(map[string]any)
		for ident, rawBefore := range prevDevs {
			before, _ := rawBefore.(map[string]any)
			after, ok := curDevs[ident].(map[string]any)
			if !ok {
				return NewSyncError("REVOKED", "")
			}
			bGen, _ := intField(before["generation"])
			aGen, _ := intField(after["generation"])
			bRev, _ := before["revoked"].(bool)
			aRev, _ := after["revoked"].(bool)
			if aGen < bGen || (bRev && !aRev && aGen == bGen) {
				return NewSyncError("REVOKED", "")
			}
		}
		prevDel, _ := previous["deleted"].(bool)
		curDel, _ := head["deleted"].(bool)
		if prevDel && !curDel {
			return NewSyncError("ROLLBACK", "")
		}
	}
	raw, err := core.CanonicalJSON(head)
	if err != nil || len(raw) > MaxHead {
		return NewSyncError("CORRUPT", "同步清单过大，需要受控归档")
	}
	return nil
}

// Heads manages authenticated manifest compare-and-swap with rollback-proof local anchors.
type Heads struct {
	Remote    Transport
	Keys      map[int][]byte
	SpaceID   string
	DeviceID  string
	AnchorGet func() *Anchor
	AnchorPut func(Anchor)
}

func (h *Heads) openHead(raw []byte) (map[string]any, error) {
	val, err := core.SyncOpen(h.Keys, h.SpaceID, raw, "head", nil)
	if err != nil {
		return nil, NewSyncError(err.Error(), "")
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, NewSyncError("CORRUPT", "")
	}
	return m, nil
}

// Read fetches head.bin, verifies the unbroken signed hash chain back to the local anchor, and updates the anchor.
func (h *Heads) Read(ctx context.Context) (map[string]any, string, error) {
	raw, etag, err := h.Remote.Read(ctx, "head.bin")
	if err != nil {
		return nil, "", err
	}
	head, err := h.openHead(raw)
	if err != nil {
		return nil, "", err
	}
	if err := ValidateHead(head, h.SpaceID, nil); err != nil {
		return nil, "", err
	}
	anchor := h.AnchorGet()
	headSeq, _ := intField(head["sequence"])
	if anchor != nil && headSeq < anchor.Sequence {
		return nil, "", NewSyncError("ROLLBACK", "")
	}
	floor := int64(0)
	if anchor != nil {
		floor = anchor.Sequence
	}

	current := head
	steps := 0
	for {
		curSeq, _ := intField(current["sequence"])
		if curSeq <= floor {
			break
		}
		parentHash, _ := current["previous"].(string)
		if !HashRe.MatchString(parentHash) {
			return nil, "", NewSyncError("ROLLBACK", "")
		}
		oldRaw, _, err := h.Remote.Read(ctx, "heads/"+parentHash+".bin")
		if err != nil {
			return nil, "", err
		}
		parent, err := h.openHead(oldRaw)
		if err != nil {
			return nil, "", err
		}
		if err := ValidateHead(parent, h.SpaceID, nil); err != nil {
			return nil, "", err
		}
		pDigest, err := core.Digest(parent)
		if err != nil || pDigest != parentHash {
			return nil, "", NewSyncError("CORRUPT", "")
		}
		if err := ValidateHead(current, h.SpaceID, parent); err != nil {
			return nil, "", err
		}
		current = parent
		steps++
		if steps > 100000 {
			return nil, "", NewSyncError("CORRUPT", "同步链需要完整校准")
		}
	}
	if anchor != nil {
		curDigest, _ := core.Digest(current)
		if curDigest != anchor.Hash {
			return nil, "", NewSyncError("ROLLBACK", "")
		}
	}

	devs, _ := head["devices"].(map[string]any)
	devRec, ok := devs[h.DeviceID].(map[string]any)
	revoked, _ := devRec["revoked"].(bool)
	deleted, _ := head["deleted"].(bool)
	if !ok || revoked || deleted {
		return nil, "", NewSyncError("REVOKED", "")
	}

	headDigest, _ := core.Digest(head)
	h.AnchorPut(Anchor{Sequence: headSeq, Hash: headDigest})
	return head, etag, nil
}

// Create initializes sequence-0 head.bin and heads/<hash>.bin in the remote store.
func (h *Heads) Create(ctx context.Context, deviceName string) (map[string]any, error) {
	if err := h.Remote.Initialize(ctx); err != nil {
		return nil, err
	}
	head := EmptyHead(h.SpaceID, h.DeviceID, deviceName)
	headDigest, err := core.Digest(head)
	if err != nil {
		return nil, err
	}
	body, err := core.SyncSeal(h.Keys, h.SpaceID, head, "head", 1)
	if err != nil {
		return nil, NewSyncError(err.Error(), "")
	}
	if _, err := h.Remote.Put(ctx, "heads/"+headDigest+".bin", body, "", true); err != nil {
		var se *SyncError
		if !errors.As(err, &se) || se.Code != "CONFLICT" {
			return nil, err
		}
		existing, _, rErr := h.Remote.Read(ctx, "heads/"+headDigest+".bin")
		if rErr != nil {
			return nil, rErr
		}
		exHead, oErr := h.openHead(existing)
		if oErr != nil || !canonicalEqual(exHead, head) {
			return nil, NewSyncError("CORRUPT", "")
		}
		body = existing
	}
	if _, err := h.Remote.Put(ctx, "head.bin", body, "", true); err != nil {
		return nil, err
	}
	h.AnchorPut(Anchor{Sequence: 0, Hash: headDigest})
	return head, nil
}

// Mutate applies fn inside a compare-and-swap retry loop using strong ETag If-Match on head.bin.
func (h *Heads) Mutate(ctx context.Context, fn func(next map[string]any) error, retries int) (map[string]any, error) {
	if retries <= 0 {
		retries = 5
	}
	for attempt := 0; attempt < retries; attempt++ {
		head, etag, err := h.Read(ctx)
		if err != nil {
			return nil, err
		}
		nextHead := deepClone(head).(map[string]any)
		if err := fn(nextHead); err != nil {
			return nil, err
		}
		if canonicalEqual(nextHead, head) {
			return head, nil
		}
		headSeq, _ := intField(head["sequence"])
		headDigest, _ := core.Digest(head)
		nextHead["sequence"] = headSeq + 1
		nextHead["previous"] = headDigest
		if err := ValidateHead(nextHead, h.SpaceID, head); err != nil {
			return nil, err
		}
		keyVer, _ := intField(nextHead["key_version"])
		if keyVer <= 0 {
			keyVer = 1
		}
		encrypted, err := core.SyncSeal(h.Keys, h.SpaceID, nextHead, "head", int(keyVer))
		if err != nil {
			return nil, NewSyncError(err.Error(), "")
		}
		nextDigest, _ := core.Digest(nextHead)
		histPath := "heads/" + nextDigest + ".bin"
		if _, err := h.Remote.Put(ctx, histPath, encrypted, "", true); err != nil {
			var se *SyncError
			if !errors.As(err, &se) || se.Code != "CONFLICT" {
				return nil, err
			}
			existing, _, rErr := h.Remote.Read(ctx, histPath)
			if rErr != nil {
				return nil, rErr
			}
			exHead, oErr := h.openHead(existing)
			if oErr != nil || !canonicalEqual(exHead, nextHead) {
				return nil, NewSyncError("CORRUPT", "")
			}
		}
		if _, err := h.Remote.Put(ctx, "head.bin", encrypted, etag, false); err != nil {
			var se *SyncError
			if errors.As(err, &se) && se.Code == "CONFLICT" {
				continue
			}
			return nil, err
		}
		h.AnchorPut(Anchor{Sequence: headSeq + 1, Hash: nextDigest})
		return nextHead, nil
	}
	return nil, NewSyncError("CONFLICT", "同步清单持续竞争，请稍后重试")
}

// PushObject encrypts an immutable sync operation object and stores it at objects/<hash>.bin.
func (h *Heads) PushObject(ctx context.Context, op map[string]any, keyVer int) (string, error) {
	if err := ValidateOperation(op, h.SpaceID); err != nil {
		return "", err
	}
	cipherBytes, err := core.SyncSeal(h.Keys, h.SpaceID, op, "object", keyVer)
	if err != nil {
		return "", NewSyncError(err.Error(), "")
	}
	hash, err := core.Digest(op)
	if err != nil {
		return "", err
	}
	if _, err := h.Remote.Put(ctx, "objects/"+hash+".bin", cipherBytes, "", true); err != nil {
		var se *SyncError
		if !errors.As(err, &se) || se.Code != "CONFLICT" {
			return "", err
		}
	}
	return hash, nil
}

// PullObject downloads and decrypts an operation object, verifying its content hash.
func (h *Heads) PullObject(ctx context.Context, hash string) (map[string]any, error) {
	if !HashRe.MatchString(hash) {
		return nil, NewSyncError("CORRUPT", "")
	}
	raw, _, err := h.Remote.Read(ctx, "objects/"+hash+".bin")
	if err != nil {
		return nil, err
	}
	val, err := core.SyncOpen(h.Keys, h.SpaceID, raw, "object", nil)
	if err != nil {
		return nil, NewSyncError(err.Error(), "")
	}
	op, ok := val.(map[string]any)
	if !ok {
		return nil, NewSyncError("CORRUPT", "")
	}
	if err := ValidateOperation(op, h.SpaceID); err != nil {
		return nil, err
	}
	actual, err := core.Digest(op)
	if err != nil || actual != hash {
		return nil, NewSyncError("CORRUPT", "")
	}
	return op, nil
}
