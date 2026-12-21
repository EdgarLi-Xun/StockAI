package core

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"filippo.io/age"
	"golang.org/x/crypto/argon2"
)

// AtomicPrivate writes private bytes to a temporary sibling file with 0600 permissions,
// fsyncs it, and atomically replaces path.
func AtomicPrivate(path string, value []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(value); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Keyring manages versioned 32-byte master keys compatible with backend/cloud/crypto.py.
type Keyring struct {
	Path   string
	Active int
	Keys   map[int][]byte
}

type keyringDisk struct {
	Active int               `json:"active"`
	Keys   map[string]string `json:"keys"`
}

// LoadKeyring reads an existing keys.json master key file.
func LoadKeyring(path string) (*Keyring, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("尚未初始化凭据主密钥，请使用 cloud CLI init: %w", err)
	}
	var disk keyringDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return nil, fmt.Errorf("主密钥文件无效: %w", err)
	}
	keys := make(map[int][]byte, len(disk.Keys))
	for kStr, vB64 := range disk.Keys {
		ver, err := strconv.Atoi(kStr)
		if err != nil {
			return nil, errors.New("主密钥文件无效")
		}
		key, err := base64.StdEncoding.DecodeString(vB64)
		if err != nil || len(key) != 32 {
			return nil, errors.New("主密钥文件无效")
		}
		keys[ver] = key
	}
	if _, ok := keys[disk.Active]; !ok {
		return nil, errors.New("主密钥文件无效")
	}
	return &Keyring{Path: path, Active: disk.Active, Keys: keys}, nil
}

// LegacyUpgradeStateKey returns the Python 3.2 upgrade HMAC key: the lowest-version master key.
func (k *Keyring) LegacyUpgradeStateKey() []byte {
	if k == nil || len(k.Keys) == 0 {
		return nil
	}
	minVer := 0
	first := true
	for ver := range k.Keys {
		if first || ver < minVer {
			minVer = ver
			first = false
		}
	}
	return append([]byte(nil), k.Keys[minVer]...)
}

// DerivedUpgradeStateKey returns the Go 4.x upgrade HMAC key derived from the active master key.
func (k *Keyring) DerivedUpgradeStateKey() []byte {
	if k == nil {
		return nil
	}
	active, ok := k.Keys[k.Active]
	if !ok {
		return nil
	}
	sum := sha256.Sum256(append([]byte("stockai-upgrades-state:"), active...))
	return append([]byte(nil), sum[:]...)
}

// CreateKeyring generates a new master key file without overwriting an existing one.
func CreateKeyring(path string) (*Keyring, error) {
	if _, err := os.Stat(path); err == nil {
		return nil, errors.New("主密钥已存在，不覆盖")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	disk := keyringDisk{
		Active: 1,
		Keys:   map[string]string{"1": base64.StdEncoding.EncodeToString(key)},
	}
	encoded, err := CompactJSON(disk)
	if err != nil {
		return nil, err
	}
	if err := AtomicPrivate(path, encoded); err != nil {
		return nil, err
	}
	return LoadKeyring(path)
}

type keyringEnvelope struct {
	Version int    `json:"version"`
	Nonce   string `json:"nonce"`
	Cipher  string `json:"cipher"`
}

// Seal encrypts plaintext with AES-256-GCM binding AAD=[site,user,resource,purpose,version].
func (k *Keyring) Seal(plaintext, site, user, resource, purpose string) (string, error) {
	ver := k.Active
	key, ok := k.Keys[ver]
	if !ok {
		return "", errors.New("活动密钥版本不存在")
	}
	aad, err := CompactJSON([]any{site, user, resource, purpose, ver})
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, []byte(plaintext), aad)
	env := keyringEnvelope{
		Version: ver,
		Nonce:   base64.StdEncoding.EncodeToString(nonce),
		Cipher:  base64.StdEncoding.EncodeToString(ct),
	}
	out, err := CompactJSON(env)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Open decrypts and authenticates an envelope created by Keyring.Seal (Python or Go).
func (k *Keyring) Open(envelope, site, user, resource, purpose string) (string, error) {
	var env keyringEnvelope
	if err := json.Unmarshal([]byte(envelope), &env); err != nil {
		return "", err
	}
	key, ok := k.Keys[env.Version]
	if !ok {
		return "", fmt.Errorf("未知密钥版本: %d", env.Version)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return "", err
	}
	ct, err := base64.StdEncoding.DecodeString(env.Cipher)
	if err != nil {
		return "", err
	}
	aad, err := CompactJSON([]any{site, user, resource, purpose, env.Version})
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// Sign computes HMAC-SHA256("stockai-control\x00" + value) with the requested key version (0 = active).
func (k *Keyring) Sign(value string, version int) (string, error) {
	if version == 0 {
		version = k.Active
	}
	key, ok := k.Keys[version]
	if !ok {
		return "", fmt.Errorf("未知密钥版本: %d", version)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("stockai-control\x00"))
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Rotate adds a new active 32-byte key while retaining prior keys for decryption/verification.
func (k *Keyring) Rotate() (int, error) {
	maxVer := 0
	for ver := range k.Keys {
		if ver > maxVer {
			maxVer = ver
		}
	}
	nextVer := maxVer + 1
	newKey := make([]byte, 32)
	if _, err := rand.Read(newKey); err != nil {
		return 0, err
	}
	k.Keys[nextVer] = newKey
	k.Active = nextVer
	disk := keyringDisk{Active: nextVer, Keys: make(map[string]string, len(k.Keys))}
	for ver, key := range k.Keys {
		disk.Keys[strconv.Itoa(ver)] = base64.StdEncoding.EncodeToString(key)
	}
	encoded, err := CompactJSON(disk)
	if err != nil {
		return 0, err
	}
	if err := AtomicPrivate(k.Path, encoded); err != nil {
		return 0, err
	}
	return nextVer, nil
}

// SyncSeal encrypts a sync payload matching backend/sync/protocol.py seal().
func SyncSeal(keys map[int][]byte, space string, value any, kind string, generation int) ([]byte, error) {
	key, ok := keys[generation]
	if !ok || len(key) != 32 {
		return nil, errors.New("KEY")
	}
	raw, err := CanonicalJSON(value)
	if err != nil {
		return nil, err
	}
	header := map[string]any{
		"protocol":    1,
		"space":       space,
		"kind":        kind,
		"key_version": generation,
	}
	aad, err := CanonicalJSON(header)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, raw, aad)
	env := map[string]any{
		"protocol":    1,
		"space":       space,
		"kind":        kind,
		"key_version": generation,
		"nonce":       base64.StdEncoding.EncodeToString(nonce),
		"cipher":      base64.StdEncoding.EncodeToString(ct),
	}
	return CanonicalJSON(env)
}

// SyncOpen decrypts a sync payload matching backend/sync/protocol.py open_sealed().
func SyncOpen(keys map[int][]byte, space string, raw []byte, kind string, expectedGen *int) (any, error) {
	var env map[string]any
	if err := DecodeJSONUseNumber(raw, &env); err != nil {
		return nil, errors.New("KEY")
	}
	protoNum, ok := env["protocol"].(json.Number)
	if !ok {
		return nil, errors.New("CORRUPT")
	}
	proto, err := protoNum.Int64()
	if err != nil || proto != 1 {
		return nil, errors.New("INCOMPATIBLE")
	}
	spaceVal, _ := env["space"].(string)
	kindVal, _ := env["kind"].(string)
	verNum, ok := env["key_version"].(json.Number)
	if !ok {
		return nil, errors.New("CORRUPT")
	}
	ver64, err := verNum.Int64()
	if err != nil {
		return nil, errors.New("CORRUPT")
	}
	ver := int(ver64)
	if spaceVal != space || kindVal != kind || (expectedGen != nil && ver != *expectedGen) {
		return nil, errors.New("CORRUPT")
	}
	key, ok := keys[ver]
	if !ok || len(key) != 32 {
		return nil, errors.New("KEY")
	}
	nonceStr, _ := env["nonce"].(string)
	cipherStr, _ := env["cipher"].(string)
	nonce, err := base64.StdEncoding.DecodeString(nonceStr)
	if err != nil {
		return nil, errors.New("KEY")
	}
	ct, err := base64.StdEncoding.DecodeString(cipherStr)
	if err != nil {
		return nil, errors.New("KEY")
	}
	header := map[string]any{
		"protocol":    1,
		"space":       spaceVal,
		"kind":        kindVal,
		"key_version": ver,
	}
	aad, err := CanonicalJSON(header)
	if err != nil {
		return nil, errors.New("CORRUPT")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("KEY")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("KEY")
	}
	plain, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, errors.New("KEY")
	}
	var out any
	if err := DecodeJSONUseNumber(plain, &out); err != nil {
		return nil, errors.New("CORRUPT")
	}
	return out, nil
}

// HubSign computes HMAC-SHA256(key, CanonicalJSON(value)) matching backend/hub/app.py Store.sign().
func HubSign(key []byte, value any) (string, error) {
	raw, err := CanonicalJSON(value)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Ed25519PublicKeyEntry returns the public key map and keyid compatible with backend/upgrades/trust.py.
func Ed25519PublicKeyEntry(pub ed25519.PublicKey) (map[string]any, string, error) {
	entry := map[string]any{
		"keytype": "ed25519",
		"public":  base64.StdEncoding.EncodeToString(pub),
	}
	keyid, err := Digest(entry)
	if err != nil {
		return nil, "", err
	}
	return entry, keyid, nil
}

// VerifyTrustEnvelope validates an Ed25519 threshold-signed envelope compatible with backend/upgrades/trust.py.
func VerifyTrustEnvelope(envelope map[string]any, root map[string]any, role string) (map[string]any, error) {
	if len(envelope) != 2 {
		return nil, errors.New("UNTRUSTED")
	}
	signed, ok := envelope["signed"].(map[string]any)
	if !ok {
		return nil, errors.New("UNTRUSTED")
	}
	sigsRaw, ok := envelope["signatures"].([]any)
	if !ok {
		return nil, errors.New("UNTRUSTED")
	}
	roles, ok := root["roles"].(map[string]any)
	if !ok {
		return nil, errors.New("UNTRUSTED")
	}
	rule, ok := roles[role].(map[string]any)
	if !ok {
		return nil, errors.New("UNTRUSTED")
	}
	keyIDsRaw, ok := rule["keyids"].([]any)
	if !ok || len(keyIDsRaw) == 0 {
		return nil, errors.New("UNTRUSTED")
	}
	allowedIDs := make(map[string]struct{}, len(keyIDsRaw))
	for _, id := range keyIDsRaw {
		if s, ok := id.(string); ok {
			allowedIDs[s] = struct{}{}
		}
	}
	threshNum, ok := rule["threshold"].(json.Number)
	if !ok {
		return nil, errors.New("UNTRUSTED")
	}
	thresh, err := threshNum.Int64()
	if err != nil || thresh < 1 || int(thresh) > len(keyIDsRaw) {
		return nil, errors.New("UNTRUSTED")
	}
	keysMap, ok := root["keys"].(map[string]any)
	if !ok {
		return nil, errors.New("UNTRUSTED")
	}
	payload, err := CanonicalJSON(signed)
	if err != nil {
		return nil, errors.New("UNTRUSTED")
	}
	good := make(map[string]struct{})
	for _, sItem := range sigsRaw {
		sigObj, ok := sItem.(map[string]any)
		if !ok {
			continue
		}
		ident, _ := sigObj["keyid"].(string)
		sigB64, _ := sigObj["sig"].(string)
		if _, allowed := allowedIDs[ident]; !allowed {
			continue
		}
		entry, ok := keysMap[ident].(map[string]any)
		if !ok {
			continue
		}
		if entry["keytype"] != "ed25519" {
			continue
		}
		entryDigest, err := Digest(entry)
		if err != nil || entryDigest != ident {
			continue
		}
		pubB64, _ := entry["public"].(string)
		pubBytes, err := base64.StdEncoding.DecodeString(pubB64)
		if err != nil || len(pubBytes) != ed25519.PublicKeySize {
			continue
		}
		sigBytes, err := base64.StdEncoding.DecodeString(sigB64)
		if err != nil || len(sigBytes) != ed25519.SignatureSize {
			continue
		}
		if ed25519.Verify(ed25519.PublicKey(pubBytes), payload, sigBytes) {
			good[ident] = struct{}{}
		}
	}
	if len(good) < int(thresh) {
		return nil, errors.New("UNTRUSTED")
	}
	return signed, nil
}

// Argon2Hash produces a PHC argon2id hash matching argon2-cffi
// PasswordHasher(time_cost=2, memory_cost=65536, parallelism=2).
func Argon2Hash(password string) (string, error) {
	if len([]rune(password)) < 12 || len([]rune(password)) > 200 {
		return "", errors.New("密码须为12至200个字符")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const (
		timeCost    uint32 = 2
		memoryCost  uint32 = 65536
		parallelism uint8  = 2
		keyLen      uint32 = 32
	)
	hash := argon2.IDKey([]byte(password), salt, timeCost, memoryCost, parallelism, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		memoryCost,
		timeCost,
		parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// Argon2Verify verifies a PHC-formatted argon2id hash created by Python argon2-cffi or Go Argon2Hash.
func Argon2Verify(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	var memoryCost, timeCost uint32
	var parallelism uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memoryCost, &timeCost, &parallelism); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, timeCost, memoryCost, parallelism, uint32(len(expected)))
	return subtle.ConstantTimeCompare(got, expected) == 1
}

// AgeEncrypt encrypts plaintext bytes to an age X25519 recipient string (age1...) using native filippo.io/age.
func AgeEncrypt(recipientStr string, plaintext []byte) ([]byte, error) {
	recipient, err := age.ParseX25519Recipient(strings.TrimSpace(recipientStr))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, recipient)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plaintext); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// AgeDecrypt decrypts an age ciphertext using one or more X25519 identity lines (AGE-SECRET-KEY-1...).
func AgeDecrypt(identityText string, ciphertext []byte) ([]byte, error) {
	identities, err := age.ParseIdentities(strings.NewReader(identityText))
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(bytes.NewReader(ciphertext), identities...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}
