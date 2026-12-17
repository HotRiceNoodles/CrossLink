package configio

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/secret"
	"gorm.io/gorm"
)

// headersMap decodes a JSON object column for YAML export; an empty or
// malformed column yields nil (nothing to export).
func headersMap(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func objectMap(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// accountDefaults normalizes an imported account: weight 0 and priority <= 0
// are not meaningful for selection, so they take the model defaults.
func accountDefaults(ae *ProviderAccountExport) (weight, priority int) {
	weight, priority = ae.Weight, ae.Priority
	if weight <= 0 {
		weight = 100
	}
	if priority <= 0 {
		priority = 1
	}
	return weight, priority
}

// accountStatus reads the bundle status: an omitted one means active, and only
// the two model statuses are accepted.
func accountStatus(ae *ProviderAccountExport) (int16, error) {
	switch {
	case ae.Status == nil:
		return model.ProviderAccountActive, nil
	case *ae.Status == model.ProviderAccountActive || *ae.Status == model.ProviderAccountDisabled:
		return *ae.Status, nil
	}
	return 0, fmt.Errorf("must be %d (disabled) or %d (active)", model.ProviderAccountDisabled, model.ProviderAccountActive)
}

// importProviderAccounts creates a provider's plan-pool accounts under
// providerID. Each insert is independent — same posture as ApplyBundle — and a
// key that repeats inside the bundle counts as a duplicate, not an error. With
// dryRun nothing is persisted and only the would-create counts are returned.
func importProviderAccounts(db *gorm.DB, encStore *secret.EncryptedDBStore, providerID int64, accounts []ProviderAccountExport, dryRun bool) (created, duplicates int, errs []string) {
	seen := make(map[string]bool, len(accounts))
	for i := range accounts {
		ae := &accounts[i]
		if !model.ValidAccountName(ae.Name) {
			errs = append(errs, fmt.Sprintf("account %q name: must be 1-%d characters", ae.Name, model.MaxAccountNameRunes))
			continue
		}

		// The bundle carries the plaintext key or an env:// reference. The
		// fingerprint and the display prefix describe THAT value: the stored
		// form is a ciphertext that differs on every encryption, so hashing it
		// would defeat both the in-bundle and the cross-import duplicate check.
		plain := ae.APIKey
		if plain == "" {
			errs = append(errs, fmt.Sprintf("account %q api_key: empty", ae.Name))
			continue
		}
		stored, err := resolveForImport(encStore, plain)
		if err != nil {
			errs = append(errs, fmt.Sprintf("account %q api_key: %v", ae.Name, err))
			continue
		}
		// env:// references fingerprint as themselves: two accounts pointing
		// at the same variable are the same credential.
		fp := secret.FingerprintKey(plain)
		if seen[fp] {
			duplicates++
			continue
		}
		seen[fp] = true

		status, err := accountStatus(ae)
		if err != nil {
			errs = append(errs, fmt.Sprintf("account %q status: %v", ae.Name, err))
			continue
		}

		quota, err := json.Marshal(ae.QuotaConfig)
		if err != nil {
			errs = append(errs, fmt.Sprintf("account %q quota_config: %v", ae.Name, err))
			continue
		}
		if len(quota) == 0 || string(quota) == "null" {
			quota = []byte("{}")
		}
		if _, err := model.ParseAccountQuotaConfig(quota); err != nil {
			errs = append(errs, fmt.Sprintf("account %q quota_config: %v", ae.Name, err))
			continue
		}
		var headers []byte
		if len(ae.ExtraHeaders) > 0 {
			if err := provider.ValidateUpstreamAccountHeaders(mustJSON(ae.ExtraHeaders)); err != nil {
				errs = append(errs, fmt.Sprintf("account %q extra_headers: %v", ae.Name, err))
				continue
			}
			headers = mustJSON(ae.ExtraHeaders)
		} else {
			headers = []byte("{}")
		}

		if dryRun {
			created++
			continue
		}
		weight, priority := accountDefaults(ae)
		now := time.Now().UTC()
		a := &model.ProviderAccount{
			ProviderID:     providerID,
			Name:           ae.Name,
			APIKey:         stored,
			KeyPrefix:      secret.MaskKey(plain),
			KeyFingerprint: fp,
			Weight:         weight,
			Priority:       priority,
			PlanTier:       ae.PlanTier,
			QuotaConfig:    quota,
			ExtraHeaders:   headers,
			Reserved:       ae.Reserved,
			// The imported key counts as rotated now; no previous key comes
			// along with a bundle.
			CredentialLifecycle: model.CredentialLifecycle{
				ExpiresAt: ae.ExpiresAt, RotationPeriodDays: ae.RotationPeriodDays, RotatedAt: &now,
			},
		}
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(a).Error; err != nil {
				return err
			}
			if status == model.ProviderAccountDisabled {
				// A zero never reaches a defaulted column through Create —
				// GORM substitutes the default (active) before the INSERT —
				// so a disabled account is created and parked in one step.
				return tx.Model(a).Update("status", status).Error
			}
			return nil
		})
		if err != nil {
			if isConstraintErr(err) {
				duplicates++
				continue
			}
			errs = append(errs, fmt.Sprintf("create account %q: %v", ae.Name, err))
			continue
		}
		created++
	}
	return created, duplicates, errs
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}
