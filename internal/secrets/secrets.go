package secrets

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	keySize   = 32
	nonceSize = chacha20poly1305.NonceSizeX
	// blob: version(1) | nonce(24) | ciphertext
	blobVersion = 1
)

// Manager holds the master key used for field-level AEAD encryption.
type Manager struct {
	key     []byte
	version byte
}

// LoadOrCreate loads master key from file or creates a new one.
func LoadOrCreate(path string) (*Manager, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) != keySize {
			return nil, fmt.Errorf("master key file has invalid length %d", len(data))
		}
		key := make([]byte, keySize)
		copy(key, data)
		return &Manager{key: key, version: blobVersion}, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
	}
	return &Manager{key: key, version: blobVersion}, nil
}

// LoadFromEnv reads 32-byte key from hex or raw env value.
func LoadFromEnv(name string) (*Manager, error) {
	v := os.Getenv(name)
	if v == "" {
		return nil, fmt.Errorf("env %s is empty", name)
	}
	// Accept raw 32-byte string or longer passphrase derived via argon2.
	key := argon2.IDKey([]byte(v), []byte("mail-cloud-master"), 1, 64*1024, 4, keySize)
	return &Manager{key: key, version: blobVersion}, nil
}

// Encrypt encrypts plaintext; returns versioned blob.
func (m *Manager) Encrypt(plain []byte) ([]byte, error) {
	if m == nil {
		return nil, errors.New("secrets manager is nil")
	}
	aead, err := chacha20poly1305.NewX(m.key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := aead.Seal(nil, nonce, plain, nil)
	out := make([]byte, 1+nonceSize+len(ct))
	out[0] = m.version
	copy(out[1:], nonce)
	copy(out[1+nonceSize:], ct)
	return out, nil
}

// EncryptString encrypts a string.
func (m *Manager) EncryptString(s string) ([]byte, error) {
	return m.Encrypt([]byte(s))
}

// Decrypt decrypts a versioned blob.
func (m *Manager) Decrypt(blob []byte) ([]byte, error) {
	if m == nil {
		return nil, errors.New("secrets manager is nil")
	}
	if len(blob) < 1+nonceSize+16 {
		return nil, errors.New("ciphertext too short")
	}
	_ = blob[0] // version reserved for key rotation
	nonce := blob[1 : 1+nonceSize]
	ct := blob[1+nonceSize:]
	aead, err := chacha20poly1305.NewX(m.key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nonce, ct, nil)
}

// DecryptString decrypts to string.
func (m *Manager) DecryptString(blob []byte) (string, error) {
	b, err := m.Decrypt(blob)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// HashPassword hashes admin password with Argon2id.
func HashPassword(password string) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	hash := argon2.IDKey([]byte(password), salt, 1, 64*1024, 4, 32)
	// format: salt(16) | hash(32)
	out := make([]byte, 16+32)
	copy(out, salt)
	copy(out[16:], hash)
	return out, nil
}

// VerifyPassword checks password against stored hash.
func VerifyPassword(password string, stored []byte) bool {
	if len(stored) != 48 {
		return false
	}
	salt := stored[:16]
	want := stored[16:]
	got := argon2.IDKey([]byte(password), salt, 1, 64*1024, 4, 32)
	if len(got) != len(want) {
		return false
	}
	var v byte
	for i := range got {
		v |= got[i] ^ want[i]
	}
	return v == 0
}

// RandomToken returns a hex-ish random token for sessions.
func RandomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	const hex = "0123456789abcdef"
	out := make([]byte, n*2)
	for i, v := range b {
		out[i*2] = hex[v>>4]
		out[i*2+1] = hex[v&0x0f]
	}
	return string(out), nil
}
