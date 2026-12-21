package core

import (
	"bytes"
	"crypto/sha256"
	"testing"
)

func TestUpgradeStateKeysMatchPythonAndGo(t *testing.T) {
	key1 := bytes.Repeat([]byte{0x11}, 32)
	key2 := bytes.Repeat([]byte{0x22}, 32)
	kr := &Keyring{
		Active: 2,
		Keys: map[int][]byte{
			1: key1,
			2: key2,
		},
	}
	legacy := kr.LegacyUpgradeStateKey()
	if !bytes.Equal(legacy, key1) {
		t.Fatalf("legacy upgrade key should be the lowest-version master key")
	}
	wantDerived := sha256.Sum256(append([]byte("stockai-upgrades-state:"), key2...))
	if !bytes.Equal(kr.DerivedUpgradeStateKey(), wantDerived[:]) {
		t.Fatalf("derived upgrade key mismatch")
	}
}
