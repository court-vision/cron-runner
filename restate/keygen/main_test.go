package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureKeyMakesOneKeyAndKeepsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity", "key.pem")
	made, err := ensureKey(path)
	if err != nil || !made {
		t.Fatalf("made=%v err=%v", made, err)
	}
	first, _ := os.ReadFile(path)
	block, _ := pem.Decode(first)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("not a PEM private key: %q", first)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if _, ok := key.(ed25519.PrivateKey); err != nil || !ok {
		t.Fatalf("not ed25519: %T %v", key, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
	made, err = ensureKey(path)
	again, _ := os.ReadFile(path)
	if err != nil || made || string(again) != string(first) {
		t.Fatalf("a second run changed the key: made=%v err=%v", made, err)
	}
}
