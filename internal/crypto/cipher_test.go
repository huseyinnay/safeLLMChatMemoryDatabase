package crypto

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func testKey() []byte {
	k := make([]byte, KeySize)
	for i := range k {
		k[i] = byte(i + 7)
	}
	return k
}

func TestEncryptDecryptAADIsolation(t *testing.T) {
	c, err := New(testKey())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ct, nonce, err := c.Encrypt("chat_messages:v1:alice:sess1:user", "Gizli sohbet mesajı")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Contains(ct, []byte("Gizli")) {
		t.Fatal("ciphertext leaked plaintext")
	}

	pt, err := c.Decrypt("chat_messages:v1:alice:sess1:user", ct, nonce)
	if err != nil || pt != "Gizli sohbet mesajı" {
		t.Fatalf("Decrypt got (%q, %v)", pt, err)
	}

	// Wrong user, session, or role AAD MUST fail
	if _, err := c.Decrypt("chat_messages:v1:bob:sess1:user", ct, nonce); err == nil {
		t.Fatal("expected cross-user AAD decrypt to fail")
	}
	if _, err := c.Decrypt("chat_messages:v1:alice:sess2:user", ct, nonce); err == nil {
		t.Fatal("expected cross-session AAD decrypt to fail")
	}
	if _, err := c.Decrypt("chat_messages:v1:alice:sess1:assistant", ct, nonce); err == nil {
		t.Fatal("expected cross-role AAD decrypt to fail")
	}
}

func TestLoadKeyPermissions(t *testing.T) {
	dir := t.TempDir()
	hexKey := []byte(hex.EncodeToString(testKey()) + "\n")

	bad := filepath.Join(dir, "bad.key")
	_ = os.WriteFile(bad, hexKey, 0o644)
	if _, err := LoadKeyFromFile(bad); err == nil {
		t.Fatal("expected 0644 key file to fail")
	}

	good := filepath.Join(dir, "good.key")
	_ = os.WriteFile(good, hexKey, 0o600)
	if _, err := LoadKeyFromFile(good); err != nil {
		t.Fatalf("expected 0600 key file to succeed: %v", err)
	}
}
