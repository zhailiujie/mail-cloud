package secrets

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	keySize   = 32
	saltSize  = 16
	nonceSize = chacha20poly1305.NonceSizeX
	// blob: version(1) | nonce(24) | ciphertext
	blobVersion = 1
	// legacySalt is the pre-per-install KDF salt. Databases created before
	// per-install salts must keep deriving with it or their data is lost.
	legacySalt = "mail-cloud-master"
)

// Manager holds the master key used for field-level AEAD encryption.
type Manager struct {
	key     []byte
	aead    cipher.AEAD // constructed once; safe for concurrent use
	version byte
}

func newManager(key []byte) (*Manager, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("master key must be %d bytes, got %d", keySize, len(key))
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	return &Manager{key: key, aead: aead, version: blobVersion}, nil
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
		return newManager(key)
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, key, 0o600); err != nil {
		return nil, err
	}
	return newManager(key)
}

// LoadFromEnv builds the master key from an env variable. A value of the form
// "hex:<64 hex chars>" is used as the raw 32-byte key. Anything else is a
// passphrase run through Argon2id with a per-install salt stored at saltPath;
// installs that predate per-install salts (dbPath exists but saltPath does
// not) keep the legacy static salt so existing data stays decryptable.
func LoadFromEnv(name, saltPath, dbPath string) (*Manager, error) {
	v := os.Getenv(name)
	if v == "" {
		return nil, fmt.Errorf("env %s is empty", name)
	}
	if rest, ok := strings.CutPrefix(v, "hex:"); ok {
		key, err := hex.DecodeString(strings.TrimSpace(rest))
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("env %s: hex: value must be %d hex chars encoding %d bytes", name, keySize*2, keySize)
		}
		return newManager(key)
	}
	salt, err := loadOrCreateSalt(saltPath, dbPath)
	if err != nil {
		return nil, err
	}
	key := argon2.IDKey([]byte(v), salt, 1, 64*1024, 4, keySize)
	return newManager(key)
}

func loadOrCreateSalt(saltPath, dbPath string) ([]byte, error) {
	data, err := os.ReadFile(saltPath)
	if err == nil {
		if len(data) != saltSize {
			return nil, fmt.Errorf("salt file %s has invalid length %d", saltPath, len(data))
		}
		return data, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if _, statErr := os.Stat(dbPath); statErr == nil {
		// Existing install whose secrets were derived with the legacy salt.
		return []byte(legacySalt), nil
	}
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(saltPath, salt, 0o600); err != nil {
		return nil, err
	}
	return salt, nil
}

// writeFileAtomic prevents a crash mid-write from leaving a truncated key or
// salt file that would permanently fail the length checks on next start.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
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
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Encrypt encrypts plaintext; returns versioned blob.
func (m *Manager) Encrypt(plain []byte) ([]byte, error) {
	if m == nil {
		return nil, errors.New("secrets manager is nil")
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := m.aead.Seal(nil, nonce, plain, nil)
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
	return m.aead.Open(nil, nonce, ct, nil)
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
