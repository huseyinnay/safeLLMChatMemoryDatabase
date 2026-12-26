package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	KeySize   = 32
	NonceSize = 12
)

// Cipher provides AES-256-GCM authenticated encryption with caller-defined AAD
// binding (user_id + session_id + role) for cryptographic user & session isolation.
type Cipher struct {
	aead cipher.AEAD
}

// New creates a Cipher from a raw 32-byte key.
func New(key []byte) (*Cipher, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("crypto: key must be exactly %d bytes (got %d)", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: aes init failed: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: gcm init failed: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// ReadOwnerSecretFile reads an owner-only (0600/0400) regular secret file up to 4096 bytes.
func ReadOwnerSecretFile(path string) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("crypto: resolve secret file %q failed: %w", path, err)
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("crypto: stat secret file %q failed: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("crypto: secret file %q must be a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("crypto: insecure permissions %#o on secret file %q (must be 0600 or 0400)", st.Mode().Perm(), path)
	}
	if st.Size() > 4096 {
		return nil, fmt.Errorf("crypto: secret file %q unexpectedly large (%d bytes)", path, st.Size())
	}
	return os.ReadFile(resolved)
}

// LoadKeyFromFile reads and parses a 256-bit key from an owner-only secret file.
func LoadKeyFromFile(path string) ([]byte, error) {
	raw, err := ReadOwnerSecretFile(path)
	if err != nil {
		return nil, err
	}
	defer Wipe(raw)
	return ParseKey(raw)
}

// ParseKey decodes a 256-bit key from raw 32 bytes, 64-char hex, or base64.
func ParseKey(raw []byte) ([]byte, error) {
	if len(raw) == KeySize {
		out := make([]byte, KeySize)
		copy(out, raw)
		return out, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == KeySize*2 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == KeySize {
			return decoded, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		if decoded, err := enc.DecodeString(trimmed); err == nil && len(decoded) == KeySize {
			return decoded, nil
		}
	}
	return nil, errors.New("crypto: invalid AES-256 key format (expected 64-char hex, base64 of 32 bytes, or raw 32 bytes)")
}

// Encrypt encrypts plaintext with AES-256-GCM using a fresh 96-bit CSPRNG nonce and AAD.
func (c *Cipher) Encrypt(aadContext, plaintext string) (ciphertext, nonce []byte, err error) {
	if aadContext == "" {
		return nil, nil, errors.New("crypto: AAD context is required")
	}
	nonce = make([]byte, NonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, fmt.Errorf("crypto: nonce generation failed: %w", err)
	}
	pt := []byte(plaintext)
	defer Wipe(pt)
	ct := c.aead.Seal(nil, nonce, pt, []byte(aadContext))
	return ct, nonce, nil
}

// Decrypt authenticates and decrypts ciphertext using the given nonce and AAD context.
func (c *Cipher) Decrypt(aadContext string, ciphertext, nonce []byte) (string, error) {
	if aadContext == "" {
		return "", errors.New("crypto: AAD context is required")
	}
	if len(nonce) != NonceSize {
		return "", fmt.Errorf("crypto: invalid nonce length %d", len(nonce))
	}
	pt, err := c.aead.Open(nil, nonce, ciphertext, []byte(aadContext))
	if err != nil {
		return "", errors.New("crypto: authentication or decryption failed")
	}
	defer Wipe(pt)
	return string(pt), nil
}

// NewUUIDv4 generates a random RFC 4122 UUID v4 string using crypto/rand.
func NewUUIDv4() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// Wipe zeroes a byte slice in memory.
func Wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
