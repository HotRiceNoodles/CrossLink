package configio

import (
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"gorm.io/datatypes"
)

// The lifecycle fields (migration 000140) travel with the provider and its
// accounts: a reserved pack and its expiry survive a restore, the rotation
// record starts over, and a previous key never leaves the instance.
func TestLifecycle_RoundTrip(t *testing.T) {
	src := setupConfigioDB(t)
	srcStore := encStoreForTest(t)
	expiry := time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC)
	period := 90
	rotated := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until, used := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)

	encOwner, err := srcStore.Encrypt("sk-owner-key")
	require.NoError(t, err)
	p := &model.Provider{Name: "zhipu-coding", DisplayName: "Zhipu Coding", AdapterType: "openai_compatible",
		BaseURL: "https://open.bigmodel.cn/api/coding/paas/v4", APIKey: encOwner, Status: 1,
		CredentialLifecycle: model.CredentialLifecycle{
			ExpiresAt: &expiry, RotationPeriodDays: &period, RotatedAt: &rotated,
			PrevAPIKey: "enc://owner-old", PrevKeyUntil: &until, PrevKeyUsedAt: &used,
		}}
	require.NoError(t, src.Create(p).Error)

	encAlice, err := srcStore.Encrypt(aliceKey)
	require.NoError(t, err)
	require.NoError(t, src.Create(&model.ProviderAccount{
		ProviderID: p.ID, Name: "alice", APIKey: encAlice, Weight: 60, Status: model.ProviderAccountActive,
		QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`), Reserved: true,
		CredentialLifecycle: model.CredentialLifecycle{
			ExpiresAt: &expiry, RotationPeriodDays: &period, RotatedAt: &rotated,
			PrevAPIKey: "enc://alice-old", PrevKeyUntil: &until, PrevKeyUsedAt: &used,
		},
	}).Error)
	// A shared account with no lifecycle at all.
	require.NoError(t, src.Create(&model.ProviderAccount{
		ProviderID: p.ID, Name: "bob", APIKey: bobKey, Status: model.ProviderAccountActive,
		QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`),
	}).Error)

	bundle, warns, err := BuildBundle(src, srcStore)
	require.NoError(t, err)
	require.Empty(t, warns)
	require.Len(t, bundle.Providers, 1)
	pe := bundle.Providers[0]
	assert.True(t, pe.ExpiresAt.Equal(expiry))
	require.NotNil(t, pe.RotationPeriodDays)
	assert.Equal(t, 90, *pe.RotationPeriodDays)
	require.Len(t, pe.Accounts, 2)
	assert.True(t, pe.Accounts[0].Reserved)
	assert.True(t, pe.Accounts[0].ExpiresAt.Equal(expiry))
	assert.Equal(t, 90, *pe.Accounts[0].RotationPeriodDays)
	assert.False(t, pe.Accounts[1].Reserved)
	assert.Nil(t, pe.Accounts[1].ExpiresAt, pe.Accounts[1].RotationPeriodDays)

	// The YAML carries the fields by name, and nothing of the previous key.
	rawBytes, err := yaml.Marshal(bundle)
	require.NoError(t, err)
	raw := string(rawBytes)
	assert.Contains(t, raw, "reserved: true")
	assert.Contains(t, raw, "expires_at: 2027-03-31T00:00:00Z")
	assert.Contains(t, raw, "rotation_period_days: 90")
	assert.NotContains(t, raw, "prev", "the rotation record and its previous key stay behind")

	dst := setupConfigioDB(t)
	report, err := ApplyBundle(dst, encStoreForTest(t), bundle, false)
	require.NoError(t, err)
	require.Empty(t, report.Errors)

	var got model.Provider
	require.NoError(t, dst.First(&got, "name = ?", "zhipu-coding").Error)
	require.NotNil(t, got.ExpiresAt, got.RotationPeriodDays, got.RotatedAt)
	assert.True(t, got.ExpiresAt.Equal(expiry))
	assert.Equal(t, 90, *got.RotationPeriodDays)
	assert.False(t, got.RotatedAt.Equal(rotated), "the imported key counts as rotated now")
	assert.Empty(t, got.PrevAPIKey)
	assert.Nil(t, got.PrevKeyUntil, got.PrevKeyUsedAt)

	rows := accountsOrdered(t, dst)
	require.Len(t, rows, 2)
	alice, bob := rows[0], rows[1]
	assert.True(t, alice.Reserved)
	require.NotNil(t, alice.ExpiresAt, alice.RotationPeriodDays, alice.RotatedAt)
	assert.True(t, alice.ExpiresAt.Equal(expiry))
	assert.Equal(t, 90, *alice.RotationPeriodDays)
	assert.Empty(t, alice.PrevAPIKey, "a previous key is never imported")
	assert.Nil(t, alice.PrevKeyUsedAt)
	assert.False(t, bob.Reserved)
	assert.Nil(t, bob.ExpiresAt, bob.RotationPeriodDays)
	require.NotNil(t, bob.RotatedAt, "every imported key has a rotation record")
	assert.Equal(t, secret.FingerprintKey(aliceKey), alice.KeyFingerprint)
}
