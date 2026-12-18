package upgrades

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

var hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// UpgradeError carries a structured error code and user-facing Chinese message matching backend/upgrades/trust.py.
type UpgradeError struct {
	Code    string
	Message string
}

func (e *UpgradeError) Error() string {
	return e.Message
}

var defaultErrorMessages = map[string]string{
	"UNTRUSTED":     "发布清单身份或签名验证失败",
	"EXPIRED":       "发布元数据已过期，未执行更新",
	"REPLAY":        "检测到旧发布元数据回放",
	"TARGET":        "升级包不适用于当前组件、平台或安装形态",
	"DOWNGRADE":     "普通更新不执行降级",
	"COMPATIBILITY": "没有已验证的兼容升级路径",
	"PACKAGE":       "升级文件长度或摘要不匹配",
	"MAINTENANCE":   "服务正在维护",
	"BUSY":          "已有升级事务或在途操作",
	"RECOVERY":      "缺少可验证的恢复材料",
	"WRITES":        "新版本已开放写入，不能直接覆盖回升级前备份",
	"CONFIRMATION":  "请确认当前具体升级计划",
	"EXECUTOR":      "需服务器运维执行此计划",
}

func NewUpgradeError(code string, msg ...string) *UpgradeError {
	if len(msg) > 0 && msg[0] != "" {
		return &UpgradeError{Code: code, Message: msg[0]}
	}
	if m, ok := defaultErrorMessages[code]; ok {
		return &UpgradeError{Code: code, Message: m}
	}
	return &UpgradeError{Code: code, Message: "升级操作未完成"}
}

// Target identifies the running component, host platform, architecture, install form, version, and capabilities.
type Target struct {
	Component    string
	Platform     string
	Architecture string
	Form         string
	Version      string
	Capabilities map[string]int
}

// SignEnvelope creates a threshold-signed envelope compatible with backend/upgrades/trust.py sign().
func SignEnvelope(signed map[string]any, keys []ed25519.PrivateKey) (map[string]any, error) {
	payload, err := core.CanonicalJSON(signed)
	if err != nil {
		return nil, err
	}
	sigs := make([]any, 0, len(keys))
	for _, priv := range keys {
		pub := priv.Public().(ed25519.PublicKey)
		_, keyid, err := core.Ed25519PublicKeyEntry(pub)
		if err != nil {
			return nil, err
		}
		sig := ed25519.Sign(priv, payload)
		sigs = append(sigs, map[string]any{
			"keyid": keyid,
			"sig":   base64.StdEncoding.EncodeToString(sig),
		})
	}
	out := map[string]any{
		"signed":     signed,
		"signatures": sigs,
	}
	// Round-trip through CanonicalJSON + DecodeJSONUseNumber so numbers use json.Number consistently.
	cloned, err := deepCloneJSON(out)
	if err != nil {
		return nil, err
	}
	return cloned.(map[string]any), nil
}

// VerifyEnvelope checks threshold Ed25519 signatures against root[roles][role].
func VerifyEnvelope(envelope map[string]any, root map[string]any, role string) (map[string]any, error) {
	normEnvAny, err := deepCloneJSON(envelope)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	normRootAny, err := deepCloneJSON(root)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	normEnv, ok1 := normEnvAny.(map[string]any)
	normRoot, ok2 := normRootAny.(map[string]any)
	if !ok1 || !ok2 {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	signed, err := core.VerifyTrustEnvelope(normEnv, normRoot, role)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	return signed, nil
}

func checkExpires(raw any, now time.Time) error {
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return NewUpgradeError("UNTRUSTED")
	}
	// Require explicit timezone offset (reject naive ISO timestamps).
	if !strings.HasSuffix(s, "Z") && !hasTZOffset(s) {
		return NewUpgradeError("UNTRUSTED")
	}
	when, err := core.ParseISO8601(s, nil)
	if err != nil {
		return NewUpgradeError("UNTRUSTED")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !when.After(now) {
		return NewUpgradeError("EXPIRED")
	}
	return nil
}

func hasTZOffset(s string) bool {
	if len(s) < 6 {
		return false
	}
	tail := s[len(s)-6:]
	return (tail[0] == '+' || tail[0] == '-') && tail[3] == ':'
}

// Trust verifies root rotations and signed release manifests against an append-only State.
type Trust struct {
	State *State
	Root  map[string]any
}

// NewTrust loads the pinned trusted-root from State or bootstraps version 1 from rootFile.
func NewTrust(state *State, rootFile string) (*Trust, error) {
	if current, ok, err := state.Get("trusted-root"); err != nil {
		return nil, err
	} else if ok {
		if rootMap, ok := current.(map[string]any); ok {
			return &Trust{State: state, Root: rootMap}, nil
		}
		return nil, NewUpgradeError("UNTRUSTED")
	}
	raw, err := os.ReadFile(rootFile)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED", "尚未安装可信发布根，请由运维配置验证后的根文件")
	}
	var env map[string]any
	if err := core.DecodeJSONUseNumber(raw, &env); err != nil {
		return nil, NewUpgradeError("UNTRUSTED", "尚未安装可信发布根，请由运维配置验证后的根文件")
	}
	rootObj, ok := env["signed"].(map[string]any)
	if !ok {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	signed, err := VerifyEnvelope(env, rootObj, "root")
	if err != nil {
		return nil, err
	}
	ver, okVer := asStrictInt(signed["version"])
	if signed["_type"] != "stockai-root/1" || !okVer || ver != 1 {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	if err := state.Put("trusted-root", signed); err != nil {
		return nil, err
	}
	return &Trust{State: state, Root: signed}, nil
}

// Rotate advances trusted-root through a strictly sequential chain of double-signed root envelopes.
func (t *Trust) Rotate(envelopes []map[string]any, now time.Time) (map[string]any, error) {
	for _, env := range envelopes {
		nextRoot, err := VerifyEnvelope(env, t.Root, "root")
		if err != nil {
			return nil, err
		}
		oldVer, _ := asStrictInt(t.Root["version"])
		newVer, okNew := asStrictInt(nextRoot["version"])
		if nextRoot["_type"] != "stockai-root/1" || !okNew || newVer != oldVer+1 {
			return nil, NewUpgradeError("REPLAY")
		}
		if _, err := VerifyEnvelope(env, nextRoot, "root"); err != nil {
			return nil, err
		}
		if err := checkExpires(nextRoot["expires"], now); err != nil {
			return nil, err
		}
		if err := t.State.Put("trusted-root", nextRoot); err != nil {
			return nil, err
		}
		t.Root = nextRoot
	}
	return t.Root, nil
}

// Candidate validates a release manifest without updating the sequence floor or rejecting downgrades.
func (t *Trust) Candidate(envelope map[string]any, target Target, now time.Time) (map[string]any, error) {
	return t.verifyRelease(envelope, target, now, false)
}

// Release validates and accepts a release manifest, recording its sequence floor against replay.
func (t *Trust) Release(envelope map[string]any, target Target, now time.Time) (map[string]any, error) {
	return t.verifyRelease(envelope, target, now, true)
}

func (t *Trust) verifyRelease(envelope map[string]any, target Target, now time.Time, accept bool) (map[string]any, error) {
	if err := checkExpires(t.Root["expires"], now); err != nil {
		return nil, err
	}
	release, err := VerifyEnvelope(envelope, t.Root, "releases")
	if err != nil {
		return nil, err
	}
	if release["_type"] != "stockai-release/1" {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	if err := checkExpires(release["expires"], now); err != nil {
		return nil, err
	}
	if release["component"] != target.Component ||
		release["platform"] != target.Platform ||
		release["architecture"] != target.Architecture ||
		release["form"] != target.Form {
		return nil, NewUpgradeError("TARGET")
	}
	seq, okSeq := asStrictInt(release["sequence"])
	if !okSeq || seq < 1 {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	channel, _ := release["channel"].(string)
	if channel != "stable" && channel != "preview" {
		return nil, NewUpgradeError("TARGET")
	}
	relDigest, err := core.Digest(release)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	slot := "release-floor:" + target.Component + ":" + channel
	if accept {
		if rawFloor, ok, err := t.State.Get(slot); err != nil {
			return nil, err
		} else if ok {
			if floorMap, ok := rawFloor.(map[string]any); ok {
				floorSeq, _ := asStrictInt(floorMap["sequence"])
				floorHash, _ := floorMap["hash"].(string)
				if seq < floorSeq || (seq == floorSeq && floorHash != relDigest) {
					return nil, NewUpgradeError("REPLAY")
				}
			}
		}
	}

	verStr, _ := release["version"].(string)
	version, err := ParseVersion(verStr)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	current, err := ParseVersion(target.Version)
	if err != nil {
		return nil, NewUpgradeError("UNTRUSTED")
	}
	if accept && version.Compare(current) < 0 {
		return nil, NewUpgradeError("DOWNGRADE")
	}
	minSourceStr, _ := release["minimum_source"].(string)
	minSource, err := ParseVersion(minSourceStr)
	if err != nil {
		return nil, NewUpgradeError("COMPATIBILITY")
	}
	acceptsMap, okAcc := release["accepts"].(map[string]any)
	if minSource.Compare(current) > 0 || !okAcc || !Compatible(acceptsMap, target.Capabilities) {
		return nil, NewUpgradeError("COMPATIBILITY")
	}
	if channel == "stable" && len(version.Pre) > 0 {
		return nil, NewUpgradeError("TARGET")
	}

	pkg, okPkg := release["package"].(map[string]any)
	if !okPkg {
		return nil, NewUpgradeError("PACKAGE")
	}
	pkgSize, okSize := asStrictInt(pkg["size"])
	pkgSha, _ := pkg["sha256"].(string)
	if !okSize || pkgSize <= 0 || pkgSize > 2*1024*1024*1024 || !hex64Re.MatchString(pkgSha) {
		return nil, NewUpgradeError("PACKAGE")
	}
	pkgURLStr, _ := pkg["url"].(string)
	parsedURL, err := url.Parse(pkgURLStr)
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Hostname() == "" || parsedURL.User != nil || parsedURL.Fragment != "" {
		return nil, NewUpgradeError("TARGET")
	}

	provides, okProv := release["provides"].(map[string]any)
	if !okProv {
		return nil, NewUpgradeError("COMPATIBILITY")
	}
	for _, field := range []string{"schema", "api", "sync"} {
		v, ok := asStrictInt(provides[field])
		if !ok || v < 1 {
			return nil, NewUpgradeError("COMPATIBILITY")
		}
	}
	if _, ok := release["rollback"].(map[string]any); !ok {
		return nil, NewUpgradeError("COMPATIBILITY")
	}
	if _, ok := release["migration"].(string); !ok {
		return nil, NewUpgradeError("COMPATIBILITY")
	}

	if accept {
		if err := t.State.Put(slot, map[string]any{"sequence": seq, "hash": relDigest}); err != nil {
			return nil, err
		}
	}
	return release, nil
}
