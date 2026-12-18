package sync

import (
	"encoding/base64"
	"encoding/json"
	"regexp"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

const (
	MaxObject = 32 * 1024 * 1024
	MaxHead   = 8 * 1024 * 1024
)

var (
	IDRe   = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,100}$`)
	HashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	PathRe = regexp.MustCompile(`^(?:(?:objects|heads)/[0-9a-f]{64}\.bin|head\.bin)$`)
)

var syncMessages = map[string]string{
	"OFFLINE":      "同步服务暂不可达，本地资料保留",
	"AUTH":         "同步凭据失效，请重新连接",
	"CONFLICT":     "远端已变化，请重新读取合并",
	"STORAGE_FULL": "同步存储空间不足",
	"INCOMPATIBLE": "服务不支持安全条件写入",
	"CORRUPT":      "同步内容或完整性验证失败",
	"ROLLBACK":     "远端状态回退或不连续，已暂停写入",
	"KEY":          "同步解密密钥不匹配",
	"REVOKED":      "设备已撤销，需重新授权并完整校准",
	"MISSING":      "指定远端空间不存在，未清空本地资料",
	"DEPENDENCY":   "依赖尚未完整接收",
	"LEASE":        "执行归属无法核验，动作已暂停",
	"QUOTA":        "跨端调用上限已用完",
	"MAINTENANCE":  "当前正在维护，已暂停同步写入",
}

// SyncError mirrors backend/sync/protocol.py SyncError.
type SyncError struct {
	Code    string
	Message string
}

func NewSyncError(code, msg string) *SyncError {
	if msg == "" {
		if m, ok := syncMessages[code]; ok {
			msg = m
		} else {
			msg = "同步操作未完成"
		}
	}
	return &SyncError{Code: code, Message: msg}
}

func (e *SyncError) Error() string { return e.Code + ": " + e.Message }

func KeyText(key []byte) string {
	return base64.URLEncoding.EncodeToString(key)
}

func ParseKey(s string) ([]byte, error) {
	b, err := base64.URLEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawURLEncoding.DecodeString(s)
	}
	if err != nil || len(b) != 32 {
		return nil, NewSyncError("KEY", "")
	}
	return b, nil
}

func SafePath(p string) error {
	if !PathRe.MatchString(p) {
		return NewSyncError("CORRUPT", "")
	}
	return nil
}

// ValidateOperation validates an operation object matching backend/sync/protocol.py validate_operation().
func ValidateOperation(op map[string]any, space string) error {
	required := []string{"id", "space", "device", "kind", "object", "parents", "deleted", "immutable", "payload", "schema", "created_at", "restores"}
	if len(op) != len(required) {
		return NewSyncError("INCOMPATIBLE", "")
	}
	for _, k := range required {
		if _, ok := op[k]; !ok {
			return NewSyncError("INCOMPATIBLE", "")
		}
	}
	if op["space"] != space {
		return NewSyncError("INCOMPATIBLE", "")
	}
	if n, ok := intField(op["schema"]); !ok || n != 1 {
		return NewSyncError("INCOMPATIBLE", "")
	}
	for _, k := range []string{"id", "device", "object"} {
		s, ok := op[k].(string)
		if !ok || !IDRe.MatchString(s) {
			return NewSyncError("CORRUPT", "")
		}
	}
	parents, ok := op["parents"].([]any)
	if !ok || len(parents) > 1000 {
		return NewSyncError("CORRUPT", "")
	}
	for _, p := range parents {
		s, ok := p.(string)
		if !ok || !HashRe.MatchString(s) {
			return NewSyncError("CORRUPT", "")
		}
	}
	if _, ok := op["deleted"].(bool); !ok {
		return NewSyncError("CORRUPT", "")
	}
	if _, ok := op["immutable"].(bool); !ok {
		return NewSyncError("CORRUPT", "")
	}
	raw, err := core.CanonicalJSON(op)
	if err != nil || len(raw) > MaxObject {
		return NewSyncError("CORRUPT", "")
	}
	return nil
}

// ThreeWayMerge recursively merges two maps relative to base, returning SyncError("CONFLICT") on divergence.
func ThreeWayMerge(base, local, remote any) (any, error) {
	if canonicalEqual(local, remote) {
		return deepClone(local), nil
	}
	if canonicalEqual(local, base) {
		return deepClone(remote), nil
	}
	if canonicalEqual(remote, base) {
		return deepClone(local), nil
	}
	bm, okB := base.(map[string]any)
	lm, okL := local.(map[string]any)
	rm, okR := remote.(map[string]any)
	if !okB || !okL || !okR {
		return nil, NewSyncError("CONFLICT", "")
	}
	keys := make(map[string]struct{})
	for k := range bm {
		keys[k] = struct{}{}
	}
	for k := range lm {
		keys[k] = struct{}{}
	}
	for k := range rm {
		keys[k] = struct{}{}
	}
	out := make(map[string]any, len(keys))
	for k := range keys {
		a, okA := bm[k]
		b, okB := lm[k]
		c, okC := rm[k]
		switch {
		case !okB && !okC:
			continue
		case okB && okC && canonicalEqual(b, c):
			out[k] = deepClone(b)
		case (!okB && !okA) && okC:
			out[k] = deepClone(c)
		case (!okC && !okA) && okB:
			out[k] = deepClone(b)
		case okB && okA && canonicalEqual(b, a):
			if okC {
				out[k] = deepClone(c)
			}
		case okC && okA && canonicalEqual(c, a):
			if okB {
				out[k] = deepClone(b)
			}
		case okA && okB && okC:
			am, okAM := a.(map[string]any)
			bm2, okBM := b.(map[string]any)
			cm, okCM := c.(map[string]any)
			if okAM && okBM && okCM {
				merged, err := ThreeWayMerge(am, bm2, cm)
				if err != nil {
					return nil, err
				}
				out[k] = merged
			} else {
				return nil, NewSyncError("CONFLICT", "")
			}
		default:
			return nil, NewSyncError("CONFLICT", "")
		}
	}
	return out, nil
}

func canonicalEqual(a, b any) bool {
	ca, err1 := core.CanonicalJSON(a)
	cb, err2 := core.CanonicalJSON(b)
	return err1 == nil && err2 == nil && string(ca) == string(cb)
}

func deepClone(v any) any {
	raw, err := core.CanonicalJSON(v)
	if err != nil {
		return v
	}
	var out any
	if err := core.DecodeJSONUseNumber(raw, &out); err != nil {
		return v
	}
	return out
}

func intField(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		i, err := x.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
