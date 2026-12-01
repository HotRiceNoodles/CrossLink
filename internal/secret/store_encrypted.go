package secret

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"

	"github.com/crosslink/internal/crypto"
	gmsm4 "github.com/tjfoc/gmsm/sm4"
)

// EncryptedDBStore provides AES-256-GCM or SM4-GCM encryption/decryption for secrets stored in the database.
//
// Format v1: "enc://" prefix, always AES-256-GCM.
// Format v2: "enc2://" prefix, AES-256-GCM (standard mode) or SM4-GCM (GM mode).
type EncryptedDBStore struct {
	mu        sync.RWMutex
	masterKey []byte   // AES: 32 bytes, SM4: 16 bytes
	previous  [][]byte // keys retired by a rotation: tried when masterKey cannot open a value
	cp        crypto.CryptoProvider
}

func NewEncryptedDBStore(masterKeyBase64 string, cp crypto.CryptoProvider) (*EncryptedDBStore, error) {
	key, err := decodeKey(masterKeyBase64, cp)
	if err != nil {
		return nil, err
	}
	return &EncryptedDBStore{masterKey: key, cp: cp}, nil
}

// GenerateKey returns a fresh master key in the encoding NewEncryptedDBStore takes.
func GenerateKey(cp crypto.CryptoProvider) (string, error) {
	key := make([]byte, cp.CipherKeySize())
	if _, err := rand.Read(key); err != nil {
		return "", fmt.Errorf("generate key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

func decodeKey(masterKeyBase64 string, cp crypto.CryptoProvider) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(masterKeyBase64)
	if err != nil {
		return nil, fmt.Errorf("decode base64 key: %w", err)
	}
	if len(key) != cp.CipherKeySize() {
		return nil, fmt.Errorf("encryption key must be %d bytes, got %d", cp.CipherKeySize(), len(key))
	}
	return key, nil
}

func (s *EncryptedDBStore) Name() string { return "enc" }

func (s *EncryptedDBStore) GetSecret(_ context.Context, key string) (string, error) {
	return s.Decrypt("enc://" + key)
}

// AsV2 returns a SecretStore handle that resolves enc2:// references.
// The wrapper reconstructs the "enc2://" prefix so Decrypt uses the correct cipher (v2/provider).
func (s *EncryptedDBStore) AsV2() SecretStore {
	return &encV2Store{store: s}
}

type encV2Store struct {
	store *EncryptedDBStore
}

func (s *encV2Store) Name() string { return "enc2" }

func (s *encV2Store) GetSecret(_ context.Context, key string) (string, error) {
	return s.store.Decrypt("enc2://" + key)
}

// IsEncrypted returns true if s starts with "enc://" or "enc2://".
func (s *EncryptedDBStore) IsEncrypted(s2 string) bool {
	return IsEncryptedRef(s2)
}

// Encrypt encrypts plaintext using the current provider's cipher (v2 format).
// Returns "enc2://base64(nonce||ciphertext||tag)".
func (s *EncryptedDBStore) Encrypt(plaintext string) (string, error) {
	s.mu.RLock()
	key := s.masterKey
	s.mu.RUnlock()

	block, err := s.newBlock(key)
	if err != nil {
		return "", fmt.Errorf("create cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create GCM: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return "enc2://" + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt decrypts an "enc://..." or "enc2://..." string back to plaintext.
// v1 (enc://) always uses AES-256-GCM for backward compatibility.
// v2 (enc2://) uses the current provider's cipher.
// A value the current key cannot open is tried against the keys retired by earlier rotations, so
// instances that have not reloaded yet, guard nodes that were not restarted, and values written
// during a rotation keep working. GCM rejects a wrong key, so a false match is not possible.
func (s *EncryptedDBStore) Decrypt(encrypted string) (string, error) {
	s.mu.RLock()
	keys := make([][]byte, 0, 1+len(s.previous))
	keys = append(keys, s.masterKey)
	keys = append(keys, s.previous...)
	s.mu.RUnlock()

	var err error
	for _, key := range keys {
		var plaintext string
		plaintext, err = s.open(key, encrypted)
		if err == nil {
			return plaintext, nil
		}
	}
	return "", err
}

func (s *EncryptedDBStore) open(key []byte, encrypted string) (string, error) {
	var useV1 bool
	var raw string
	if strings.HasPrefix(encrypted, "enc2://") {
		raw = strings.TrimPrefix(encrypted, "enc2://")
	} else {
		raw = strings.TrimPrefix(encrypted, "enc://")
		useV1 = true
	}

	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", fmt.Errorf("decode base64: %w", err)
	}

	var block cipher.Block
	if useV1 {
		// Legacy: always AES-256-GCM with a 32-byte key
		block, err = aes.NewCipher(key)
	} else {
		block, err = s.newBlock(key)
	}
	if err != nil {
		return "", fmt.Errorf("create cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create GCM: %w", err)
	}
	nonceSize := aead.NonceSize()
	if len(data) < nonceSize+aead.Overhead() {
		return "", fmt.Errorf("ciphertext too short")
	}
	nonce, ciphertext := data[:nonceSize], data[nonceSize:]
	plaintext, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}
	return string(plaintext), nil
}

// SetMasterKey replaces the encryption key. Used during key rotation.
func (s *EncryptedDBStore) SetMasterKey(masterKeyBase64 string) error {
	key, err := decodeKey(masterKeyBase64, s.cp)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.masterKey = key
	s.mu.Unlock()
	return nil
}

// SetPreviousKeys names the keys a rotation retired. They are only ever used to decrypt; a wrong or
// empty list leaves the store with the current key alone. All keys are validated before any is set.
func (s *EncryptedDBStore) SetPreviousKeys(masterKeysBase64 []string) error {
	keys := make([][]byte, 0, len(masterKeysBase64))
	for _, k := range masterKeysBase64 {
		key, err := decodeKey(k, s.cp)
		if err != nil {
			return err
		}
		keys = append(keys, key)
	}
	s.mu.Lock()
	s.previous = keys
	s.mu.Unlock()
	return nil
}

// Key returns the current master key in the encoding NewEncryptedDBStore takes.
func (s *EncryptedDBStore) Key() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return base64.StdEncoding.EncodeToString(s.masterKey)
}

// newBlock creates the appropriate cipher.Block based on the crypto provider.
func (s *EncryptedDBStore) newBlock(key []byte) (cipher.Block, error) {
	if s.cp.CipherKeySize() == 16 {
		return gmsm4.NewCipher(key)
	}
	return aes.NewCipher(key)
}
