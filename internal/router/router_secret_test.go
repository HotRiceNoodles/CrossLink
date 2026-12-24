package router

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/secret"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A provider whose stored key the active encryption key cannot open is left
// out of the plan. It used to stay in with its ciphertext as the key, and
// the adapter sent that upstream as the credential.

func storeUnder(t *testing.T, keyByte byte) *secret.EncryptedDBStore {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = keyByte
	}
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	store, err := secret.NewEncryptedDBStore(base64.StdEncoding.EncodeToString(key), cp)
	require.NoError(t, err)
	return store
}

// storedUnder encrypts plaintext under the given throwaway key and returns
// the stored reference.
func storedUnder(t *testing.T, keyByte byte, plaintext string) string {
	t.Helper()
	ref, err := storeUnder(t, keyByte).Encrypt(plaintext)
	require.NoError(t, err)
	return ref
}

func TestResolver_Resolve_LeavesOutProvidersWhoseStoredKeyCannotBeOpened(t *testing.T) {
	reg := provider.NewRegistry()
	reg.Register("openable", &mockProvider{name: "openable"})
	reg.Register("locked", &mockProvider{name: "locked"})
	strategies := map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}
	locked := storedUnder(t, 2, "sk-written-under-another-key")
	openable := storedUnder(t, 1, "sk-plaintext")

	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{
		"both": {
			{ID: 1, ProviderModel: "m", Weight: 1, Status: 1, Provider: model.Provider{Name: "locked", Status: 1, APIKey: locked}},
			{ID: 2, ProviderModel: "m", Weight: 1, Status: 1, Provider: model.Provider{Name: "openable", Status: 1, APIKey: openable}},
		},
		"locked-only": {
			{ID: 3, ProviderModel: "m", Weight: 1, Status: 1, Provider: model.Provider{Name: "locked", Status: 1, APIKey: locked}},
		},
	}}
	active := storeUnder(t, 1)
	resolver := secret.NewSecretResolver(time.Minute)
	resolver.Register(active)
	resolver.Register(active.AsV2())
	r := NewResolver(reg, repo, provider.NewHealthTracker(), strategies, nil, nil, resolver, nil)

	routes, err := r.Resolve(context.Background(), "both", 0)
	require.NoError(t, err)
	require.NotEmpty(t, routes)
	for _, rt := range routes {
		require.NotNil(t, rt.ProviderRow)
		assert.Equal(t, "openable", rt.ProviderRow.Name, "a provider whose key cannot be opened is not on the route")
		assert.Equal(t, "sk-plaintext", rt.ProviderRow.APIKey, "the route carries the opened key")
	}

	_, err = r.Resolve(context.Background(), "locked-only", 0)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoActiveProvider, "same class as every route filtered out: 503, not 404")
	assert.ErrorIs(t, err, ErrSecretUnopenable)
}
