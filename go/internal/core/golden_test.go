package core

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
)

type cryptoGolden struct {
	CanonicalCases []struct {
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		Canonical string          `json:"canonical"`
		Digest    string          `json:"digest"`
	} `json:"canonical_cases"`
	Keyring struct {
		Key1B64        string `json:"key1_b64"`
		Key2B64        string `json:"key2_b64"`
		Active         int    `json:"active"`
		Plaintext      string `json:"plaintext"`
		Site           string `json:"site"`
		User           string `json:"user"`
		Resource       string `json:"resource"`
		Purpose        string `json:"purpose"`
		SealedEnvelope string `json:"sealed_envelope"`
		SignV1Input    string `json:"sign_v1_input"`
		SignV1Hex      string `json:"sign_v1_hex"`
		SignV2Input    string `json:"sign_v2_input"`
		SignV2Hex      string `json:"sign_v2_hex"`
	} `json:"keyring"`
	SyncProtocol struct {
		Key1B64    string          `json:"key1_b64"`
		Key2B64    string          `json:"key2_b64"`
		Space      string          `json:"space"`
		Kind       string          `json:"kind"`
		Generation int             `json:"generation"`
		Payload    json.RawMessage `json:"payload"`
		SealedJSON string          `json:"sealed_json"`
	} `json:"sync_protocol"`
	Ed25519Trust struct {
		SeedB64         string          `json:"seed_b64"`
		PublicKey       map[string]any  `json:"public_key"`
		KeyID           string          `json:"keyid"`
		RootEnvelope    json.RawMessage `json:"root_envelope"`
		ReleaseEnvelope json.RawMessage `json:"release_envelope"`
	} `json:"ed25519_trust"`
	Argon2 struct {
		Password      string `json:"password"`
		PHCHash       string `json:"phc_hash"`
		WrongPassword string `json:"wrong_password"`
	} `json:"argon2"`
	HubHMAC struct {
		KeyB64       string          `json:"key_b64"`
		Value        json.RawMessage `json:"value"`
		SignatureHex string          `json:"signature_hex"`
	} `json:"hub_hmac"`
}

func loadCryptoGolden(t *testing.T) cryptoGolden {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "crypto.json"))
	if err != nil {
		t.Fatalf("read golden crypto.json: %v", err)
	}
	var g cryptoGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("unmarshal golden crypto.json: %v", err)
	}
	return g
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode b64: %v", err)
	}
	return b
}

func TestGoldenCanonicalJSON(t *testing.T) {
	g := loadCryptoGolden(t)
	for _, tc := range g.CanonicalCases {
		t.Run(tc.Name, func(t *testing.T) {
			var parsed any
			if err := DecodeJSONUseNumber(tc.Input, &parsed); err != nil {
				t.Fatalf("decode input: %v", err)
			}
			got, err := CanonicalJSON(parsed)
			if err != nil {
				t.Fatalf("CanonicalJSON error: %v", err)
			}
			if string(got) != tc.Canonical {
				t.Fatalf("canonical mismatch:\n got: %s\nwant: %s", string(got), tc.Canonical)
			}
			gotDigest, err := Digest(parsed)
			if err != nil {
				t.Fatalf("Digest error: %v", err)
			}
			if gotDigest != tc.Digest {
				t.Fatalf("digest mismatch: got %s want %s", gotDigest, tc.Digest)
			}
		})
	}
	// Also test Go native float64 zero renders as 0.0 to match Python float.
	raw, err := CanonicalJSON(map[string]any{"int": 100, "float_frac": 12.34, "float_zero": 0.0, "neg": -0.05})
	if err != nil {
		t.Fatalf("native float CanonicalJSON: %v", err)
	}
	want := `{"float_frac":12.34,"float_zero":0.0,"int":100,"neg":-0.05}`
	if string(raw) != want {
		t.Fatalf("native float canonical mismatch: got %s want %s", string(raw), want)
	}
}

func TestGoldenKeyringInterop(t *testing.T) {
	g := loadCryptoGolden(t)
	kr := &Keyring{
		Path:   filepath.Join(t.TempDir(), "keys.json"),
		Active: g.Keyring.Active,
		Keys: map[int][]byte{
			1: mustB64(t, g.Keyring.Key1B64),
			2: mustB64(t, g.Keyring.Key2B64),
		},
	}

	plain, err := kr.Open(g.Keyring.SealedEnvelope, g.Keyring.Site, g.Keyring.User, g.Keyring.Resource, g.Keyring.Purpose)
	if err != nil {
		t.Fatalf("open python keyring envelope failed: %v", err)
	}
	if plain != g.Keyring.Plaintext {
		t.Fatalf("plaintext mismatch: got %q want %q", plain, g.Keyring.Plaintext)
	}

	// Wrong AAD must fail.
	if _, err := kr.Open(g.Keyring.SealedEnvelope, g.Keyring.Site, "other_user", g.Keyring.Resource, g.Keyring.Purpose); err == nil {
		t.Fatal("expected AAD mismatch to fail")
	}

	// Round-trip Go seal -> open.
	sealedGo, err := kr.Seal(g.Keyring.Plaintext, g.Keyring.Site, g.Keyring.User, g.Keyring.Resource, g.Keyring.Purpose)
	if err != nil {
		t.Fatalf("Go Seal failed: %v", err)
	}
	plainGo, err := kr.Open(sealedGo, g.Keyring.Site, g.Keyring.User, g.Keyring.Resource, g.Keyring.Purpose)
	if err != nil || plainGo != g.Keyring.Plaintext {
		t.Fatalf("Go round-trip failed: err=%v plain=%q", err, plainGo)
	}

	// Control signatures must match Python byte-for-byte.
	sig1, err := kr.Sign(g.Keyring.SignV1Input, 1)
	if err != nil || sig1 != g.Keyring.SignV1Hex {
		t.Fatalf("sign v1 mismatch: err=%v got=%s want=%s", err, sig1, g.Keyring.SignV1Hex)
	}
	sig2, err := kr.Sign(g.Keyring.SignV2Input, 2)
	if err != nil || sig2 != g.Keyring.SignV2Hex {
		t.Fatalf("sign v2 mismatch: err=%v got=%s want=%s", err, sig2, g.Keyring.SignV2Hex)
	}
}

func TestGoldenSyncProtocolInterop(t *testing.T) {
	g := loadCryptoGolden(t)
	keys := map[int][]byte{
		1: mustB64(t, g.SyncProtocol.Key1B64),
		2: mustB64(t, g.SyncProtocol.Key2B64),
	}
	gen := g.SyncProtocol.Generation
	opened, err := SyncOpen(keys, g.SyncProtocol.Space, []byte(g.SyncProtocol.SealedJSON), g.SyncProtocol.Kind, &gen)
	if err != nil {
		t.Fatalf("SyncOpen python payload failed: %v", err)
	}
	gotCanon, err := CanonicalJSON(opened)
	if err != nil {
		t.Fatalf("canonical opened: %v", err)
	}
	var wantVal any
	if err := DecodeJSONUseNumber(g.SyncProtocol.Payload, &wantVal); err != nil {
		t.Fatalf("decode want payload: %v", err)
	}
	wantCanon, err := CanonicalJSON(wantVal)
	if err != nil {
		t.Fatalf("canonical want: %v", err)
	}
	if string(gotCanon) != string(wantCanon) {
		t.Fatalf("sync payload mismatch:\n got: %s\nwant: %s", gotCanon, wantCanon)
	}

	// Go seal -> open round-trip.
	sealed, err := SyncSeal(keys, g.SyncProtocol.Space, wantVal, g.SyncProtocol.Kind, gen)
	if err != nil {
		t.Fatalf("SyncSeal failed: %v", err)
	}
	reopened, err := SyncOpen(keys, g.SyncProtocol.Space, sealed, g.SyncProtocol.Kind, &gen)
	if err != nil {
		t.Fatalf("SyncOpen round-trip failed: %v", err)
	}
	reCanon, _ := CanonicalJSON(reopened)
	if string(reCanon) != string(wantCanon) {
		t.Fatalf("sync round-trip mismatch: got %s want %s", reCanon, wantCanon)
	}
}

func TestGoldenEd25519TrustInterop(t *testing.T) {
	g := loadCryptoGolden(t)
	priv := ed25519.NewKeyFromSeed(mustB64(t, g.Ed25519Trust.SeedB64))
	pub := priv.Public().(ed25519.PublicKey)
	_, keyid, err := Ed25519PublicKeyEntry(pub)
	if err != nil {
		t.Fatalf("Ed25519PublicKeyEntry: %v", err)
	}
	if keyid != g.Ed25519Trust.KeyID {
		t.Fatalf("keyid mismatch: got %s want %s", keyid, g.Ed25519Trust.KeyID)
	}

	var rootEnv, releaseEnv map[string]any
	if err := DecodeJSONUseNumber(g.Ed25519Trust.RootEnvelope, &rootEnv); err != nil {
		t.Fatalf("decode root envelope: %v", err)
	}
	if err := DecodeJSONUseNumber(g.Ed25519Trust.ReleaseEnvelope, &releaseEnv); err != nil {
		t.Fatalf("decode release envelope: %v", err)
	}
	rootSigned := rootEnv["signed"].(map[string]any)
	if _, err := VerifyTrustEnvelope(rootEnv, rootSigned, "root"); err != nil {
		t.Fatalf("verify python root envelope failed: %v", err)
	}
	if _, err := VerifyTrustEnvelope(releaseEnv, rootSigned, "releases"); err != nil {
		t.Fatalf("verify python release envelope failed: %v", err)
	}
}

func TestGoldenArgon2AndHubHMAC(t *testing.T) {
	g := loadCryptoGolden(t)
	if !Argon2Verify(g.Argon2.PHCHash, g.Argon2.Password) {
		t.Fatal("failed to verify Python argon2-cffi PHC hash")
	}
	if Argon2Verify(g.Argon2.PHCHash, g.Argon2.WrongPassword) {
		t.Fatal("wrong password unexpectedly verified")
	}
	goHash, err := Argon2Hash(g.Argon2.Password)
	if err != nil {
		t.Fatalf("Argon2Hash failed: %v", err)
	}
	if !Argon2Verify(goHash, g.Argon2.Password) {
		t.Fatal("Go Argon2Hash round-trip failed")
	}

	var val any
	if err := DecodeJSONUseNumber(g.HubHMAC.Value, &val); err != nil {
		t.Fatalf("decode hub value: %v", err)
	}
	sig, err := HubSign(mustB64(t, g.HubHMAC.KeyB64), val)
	if err != nil {
		t.Fatalf("HubSign failed: %v", err)
	}
	if sig != g.HubHMAC.SignatureHex {
		t.Fatalf("hub hmac mismatch: got %s want %s", sig, g.HubHMAC.SignatureHex)
	}
}

func TestNativeAgeRoundTrip(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generate age identity: %v", err)
	}
	msg := []byte("StockAI encrypted backup payload 中文测试 2026")
	ct, err := AgeEncrypt(id.Recipient().String(), msg)
	if err != nil {
		t.Fatalf("AgeEncrypt failed: %v", err)
	}
	pt, err := AgeDecrypt(id.String(), ct)
	if err != nil {
		t.Fatalf("AgeDecrypt failed: %v", err)
	}
	if string(pt) != string(msg) {
		t.Fatalf("age round-trip mismatch: got %q want %q", pt, msg)
	}
}
