package configio

import (
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	aliceKey = "sk-plan-alice-0001"
	bobKey   = "sk-plan-bob-0002"
)

// poolBundle is a one-provider bundle whose pool is the given accounts.
func poolBundle(accounts ...ProviderAccountExport) *ExportBundle {
	return &ExportBundle{
		Version: BundleVersion,
		Providers: []ProviderExport{{
			Name: "zhipu-coding", DisplayName: "Zhipu Coding", AdapterType: "openai_compatible",
			BaseURL: "https://open.bigmodel.cn/api/coding/paas/v4", APIKey: "sk-owner-key", Status: 1,
			Accounts: accounts,
		}},
	}
}

func int16p(v int16) *int16 { return &v }

func accountsOrdered(t *testing.T, db *gorm.DB) []model.ProviderAccount {
	t.Helper()
	var rows []model.ProviderAccount
	require.NoError(t, db.Order("id").Find(&rows).Error)
	return rows
}

func TestApplyBundle_AccountStatusIsFaithful(t *testing.T) {
	dst := setupConfigioDB(t)
	store := encStoreForTest(t)
	report, err := ApplyBundle(dst, store, poolBundle(
		ProviderAccountExport{Name: "alice", APIKey: aliceKey, Weight: 60, Priority: 2, Status: int16p(model.ProviderAccountActive), PlanTier: "pro",
			QuotaConfig: map[string]any{"limit_5h_requests": 200}, ExtraHeaders: map[string]string{"X-Account-Tag": "team-a"}},
		// Disabled on purpose: a restore must not re-arm the key.
		ProviderAccountExport{Name: "bob", APIKey: bobKey, Status: int16p(model.ProviderAccountDisabled)},
		// No status at all (hand-written bundle): the account is usable.
		ProviderAccountExport{Name: "carol", APIKey: "env://CAROL_PLAN_KEY"},
	), false)
	require.NoError(t, err)
	require.Empty(t, report.Errors)
	assert.Equal(t, 3, report.Created.Accounts)
	assert.Empty(t, report.Skipped)

	rows := accountsOrdered(t, dst)
	require.Len(t, rows, 3)

	// The fingerprint and the display prefix describe the KEY, not the stored
	// ciphertext: the ciphertext differs on every encryption, so a fingerprint
	// taken from it would never match a later import or the admin CRUD path.
	alice := rows[0]
	dec, err := store.Decrypt(alice.APIKey)
	require.NoError(t, err)
	assert.Equal(t, aliceKey, dec)
	assert.Equal(t, secret.FingerprintKey(aliceKey), alice.KeyFingerprint)
	assert.NotEqual(t, secret.FingerprintKey(alice.APIKey), alice.KeyFingerprint)
	assert.Equal(t, "sk-pla…0001", alice.KeyPrefix)
	assert.Equal(t, 60, alice.Weight)
	assert.Equal(t, 2, alice.Priority)
	assert.Equal(t, model.ProviderAccountActive, alice.Status)
	assert.Equal(t, "pro", alice.PlanTier)
	assert.JSONEq(t, `{"limit_5h_requests":200}`, string(alice.QuotaConfig))
	assert.JSONEq(t, `{"X-Account-Tag":"team-a"}`, string(alice.ExtraHeaders))
	assert.False(t, alice.CreatedAt.IsZero(), "created_at is still stamped with an explicit column selection")
	assert.Nil(t, alice.CooldownUntil)

	assert.Equal(t, model.ProviderAccountDisabled, rows[1].Status, "status: 0 must survive the import")
	assert.Equal(t, 100, rows[1].Weight, "weight defaults when unset")
	assert.Equal(t, 1, rows[1].Priority, "priority defaults when unset")

	carol := rows[2]
	assert.Equal(t, "env://CAROL_PLAN_KEY", carol.APIKey, "env:// is stored verbatim")
	assert.Equal(t, model.ProviderAccountActive, carol.Status, "an omitted status imports active")
	assert.Equal(t, secret.FingerprintKey("env://CAROL_PLAN_KEY"), carol.KeyFingerprint)
	assert.JSONEq(t, `{}`, string(carol.QuotaConfig))
	assert.JSONEq(t, `{}`, string(carol.ExtraHeaders))
}

func TestApplyBundle_AccountsRoundTrip(t *testing.T) {
	src := setupConfigioDB(t)
	srcStore := encStoreForTest(t)
	encOwner, err := srcStore.Encrypt("sk-owner-key")
	require.NoError(t, err)
	p := &model.Provider{Name: "zhipu-coding", DisplayName: "Zhipu Coding", AdapterType: "openai_compatible",
		BaseURL: "https://open.bigmodel.cn/api/coding/paas/v4", APIKey: encOwner, Status: 1}
	require.NoError(t, src.Create(p).Error)
	encAlice, err := srcStore.Encrypt(aliceKey)
	require.NoError(t, err)
	encBob, err := srcStore.Encrypt(bobKey)
	require.NoError(t, err)
	require.NoError(t, src.Create(&model.ProviderAccount{
		ProviderID: p.ID, Name: "alice", APIKey: encAlice, Weight: 60, Priority: 2,
		Status: model.ProviderAccountActive, PlanTier: "pro",
		QuotaConfig:  []byte(`{"limit_5h_requests":200,"limit_weekly_requests":1000,"monthly_fee":20}`),
		ExtraHeaders: []byte(`{"X-Account-Tag":"team-a"}`),
	}).Error)
	// bob is disabled the way the admin path disables an account: an explicit
	// update, because Create turns a zero status into the column default.
	require.NoError(t, src.Create(&model.ProviderAccount{
		ProviderID: p.ID, Name: "bob", APIKey: encBob,
		QuotaConfig: []byte(`{}`), ExtraHeaders: []byte(`{}`),
	}).Error)
	require.NoError(t, src.Model(&model.ProviderAccount{}).Where("name = ?", "bob").
		Update("status", model.ProviderAccountDisabled).Error)
	require.NoError(t, src.Create(&model.ProviderAccount{
		ProviderID: p.ID, Name: "gone", APIKey: "env://GONE", Status: model.ProviderAccountActive,
		QuotaConfig: []byte(`{}`), ExtraHeaders: []byte(`{}`),
	}).Error)
	require.NoError(t, src.Where("name = ?", "gone").Delete(&model.ProviderAccount{}).Error)

	bundle, warns, err := BuildBundle(src, srcStore)
	require.NoError(t, err)
	require.Empty(t, warns)
	require.Len(t, bundle.Providers, 1)
	accts := bundle.Providers[0].Accounts
	require.Len(t, accts, 2, "a soft-deleted account is not configuration")
	assert.Equal(t, aliceKey, accts[0].APIKey, "the bundle carries the key, not the ciphertext")
	assert.Equal(t, 60, accts[0].Weight)
	assert.Equal(t, "pro", accts[0].PlanTier)
	require.NotNil(t, accts[0].Status)
	assert.Equal(t, model.ProviderAccountActive, *accts[0].Status)
	require.NotNil(t, accts[1].Status)
	assert.Equal(t, model.ProviderAccountDisabled, *accts[1].Status)

	dst := setupConfigioDB(t)
	report, err := ApplyBundle(dst, encStoreForTest(t), bundle, false)
	require.NoError(t, err)
	require.Empty(t, report.Errors)
	assert.Equal(t, 1, report.Created.Providers)
	assert.Equal(t, 2, report.Created.Accounts)

	rows := accountsOrdered(t, dst)
	require.Len(t, rows, 2)
	assert.Equal(t, "alice", rows[0].Name)
	assert.Equal(t, model.ProviderAccountDisabled, rows[1].Status)
	assert.Equal(t, secret.FingerprintKey(aliceKey), rows[0].KeyFingerprint)
	assert.Equal(t, secret.FingerprintKey(bobKey), rows[1].KeyFingerprint)

	// Re-import: the provider exists, so its pool is skipped as a whole.
	report2, err := ApplyBundle(dst, encStoreForTest(t), bundle, false)
	require.NoError(t, err)
	assert.Equal(t, 0, report2.Created.Accounts)
	skippedAccounts := 0
	for _, s := range report2.Skipped {
		if s.Type == "provider_account" {
			skippedAccounts++
			assert.Equal(t, "provider exists", s.Reason)
		}
	}
	assert.Equal(t, 2, skippedAccounts)
	assert.Len(t, accountsOrdered(t, dst), 2, "re-import must not duplicate pool accounts")
}

func TestApplyBundle_AccountDuplicatesAndErrors(t *testing.T) {
	bundle := poolBundle(
		ProviderAccountExport{Name: "alice", APIKey: aliceKey},
		// The same key twice under another name is one credential.
		ProviderAccountExport{Name: "alice-copy", APIKey: aliceKey},
		ProviderAccountExport{Name: "same-var-a", APIKey: "env://SHARED_KEY"},
		ProviderAccountExport{Name: "same-var-b", APIKey: "env://SHARED_KEY"},
		ProviderAccountExport{Name: "no-key", APIKey: ""},
		ProviderAccountExport{Name: "bad-quota", APIKey: "k-bad-quota-000001", QuotaConfig: map[string]any{"limit_5h_requests": -5}},
		ProviderAccountExport{Name: "bad-headers", APIKey: "k-bad-headers-00001", ExtraHeaders: map[string]string{"Authorization": "Bearer x"}},
		ProviderAccountExport{Name: "bad-status", APIKey: "k-bad-status-000001", Status: int16p(7)},
		ProviderAccountExport{Name: "", APIKey: "k-no-name-000000001"},
		// 41 characters: the column is 64 wide, but a delete appends "#del#<id>".
		ProviderAccountExport{Name: strings.Repeat("长", 41), APIKey: "k-long-name-0000001"},
	)

	dst := setupConfigioDB(t)
	dry, err := ApplyBundle(dst, encStoreForTest(t), bundle, true)
	require.NoError(t, err)
	assert.Equal(t, 2, dry.Created.Accounts, "alice and same-var-a: the dry-run counts what a real run would create")
	assert.Len(t, accountsOrdered(t, dst), 0, "dry-run writes nothing")

	report, err := ApplyBundle(dst, encStoreForTest(t), bundle, false)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Created.Providers)
	assert.Equal(t, 2, report.Created.Accounts, "dry-run and real run agree")
	assert.Len(t, report.Errors, 6)
	for _, want := range []string{
		`account "no-key" api_key: empty`,
		`account "bad-quota" quota_config:`,
		`account "bad-headers" extra_headers:`,
		`account "bad-status" status:`,
		`account "" name:`,
		`name: must be 1-40 characters`,
	} {
		assert.Contains(t, strings.Join(report.Errors, "\n"), want)
	}
	dupSkips := 0
	for _, s := range report.Skipped {
		if s.Type == "provider_account" && s.Reason == "duplicate api_key" {
			dupSkips++
		}
	}
	assert.Equal(t, 2, dupSkips)

	names := make([]string, 0, 2)
	for _, row := range accountsOrdered(t, dst) {
		names = append(names, row.Name)
	}
	assert.Equal(t, []string{"alice", "same-var-a"}, names, "one bad account does not block its siblings")
}
