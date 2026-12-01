package mcp

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/secret"
)

func keyStore(t *testing.T, b byte) *secret.EncryptedDBStore {
	t.Helper()
	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto provider: %v", err)
	}
	store, err := secret.NewEncryptedDBStore(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)), cp)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return store
}

// A stored credential the active key cannot open must not reach the upstream as if it were the
// credential: that sends stored ciphertext as a bearer token and hides the real problem.
func TestDecryptValueNeverHandsOnCiphertext(t *testing.T) {
	store := keyStore(t, 7)
	svc := NewMCPService(nil, NewRegistry(), config.MCPConfig{}, store)
	own, err := store.Encrypt("own-token")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	lost, err := keyStore(t, 9).Encrypt("written-under-another-key")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	if got := svc.decryptValue(own); got != "own-token" {
		t.Errorf("own value: %q", got)
	}
	if got := svc.decryptValue("plain-token"); got != "plain-token" {
		t.Errorf("plain value: %q", got)
	}
	if got := svc.decryptValue(lost); got != "" {
		t.Errorf("a value the key cannot open was handed on: %q", got)
	}

	keyless := NewMCPService(nil, NewRegistry(), config.MCPConfig{}, nil)
	if got := keyless.decryptValue(own); got != "" {
		t.Errorf("without a key an encrypted value was handed on: %q", got)
	}
	if got := keyless.decryptValue("plain-token"); got != "plain-token" {
		t.Errorf("plain value without a key: %q", got)
	}
}
