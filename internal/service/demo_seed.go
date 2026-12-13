package service

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// Demo provider/key constants. The demo key is a FIXED literal (embedded in the
// /demo try page JS), NOT generated — so do not call GenerateRawKey here.
const (
	demoProviderName = "mock-demo"
	demoKeyPrefix    = "cl-demo" // first 7 chars of the demo key literal
	demoKeySetting   = "demo_api_key"
)

// ResolveDemoKey returns the demo API key for this deployment: the one set in
// config/env is honoured by the caller; when demo mode is enabled without one
// it loads the persisted key from system_settings, generating and persisting
// a fresh cl-demo-<48 hex> on first use. The demo key is a mock-only public
// credential (AllowedModels bounds it to mock backends), so persisting it in
// plaintext and logging it at INFO is by design — the self-hosting operator
// has no other channel to learn an auto-generated key.
func ResolveDemoKey(db *gorm.DB) string {
	var setting model.SystemSetting
	// Qualified column (not `key` = ?) — the bare word is a SQL keyword and
	// the quoting differs per dialect; qualification works everywhere.
	if err := db.Where("system_settings.key = ?", demoKeySetting).First(&setting).Error; err == nil {
		if key := strings.TrimSpace(setting.Value); key != "" {
			return key
		}
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is an environment-level emergency; fall back to
		// a constant rather than refusing the (mock-only) demo mode.
		slog.Error("demo key generation failed; using placeholder", "error", err)
		return "cl-demo-disabled"
	}
	key := "cl-demo-" + hex.EncodeToString(buf)
	if err := db.Save(&model.SystemSetting{Key: demoKeySetting, Value: key}).Error; err != nil {
		// Still return it: seeding this boot works; it just rotates on restart.
		slog.Warn("demo key could not be persisted; it will change on restart", "error", err)
	}
	slog.Info("demo mode: generated demo api key (mock-only)", "key", key)
	return key
}

var demoModels = []string{"mock-sonnet", "mock-gpt4"}

// EnsureDemoSeed idempotently seeds a mock provider + 2 mock models + a demo
// API key for the zero-cost demo mode. It creates NO admin user and NO usage
// logs. The demo key is the fixed literal (needed to embed in the /demo page).
//
// Safety model: the operator explicitly set demo.enabled=true (the intent
// signal), and the seeded demo key is mock-only via AllowedModels
// (enforced by middleware.Auth — it cannot route to billed backends even when
// real providers exist). So seeding is safe in any environment; we only WARN
// on conditions that suggest an operator surprise (existing real providers)
// rather than refusing — refusing would make the demo unrunnable on any
// non-fresh gateway, defeating its purpose.
//
// Idempotent: keyed on provider name + key prefix, so re-runs are a no-op
// except that a provider claimed for an organization is released back to the
// platform: the demo serves every organization.
func EnsureDemoSeed(db *gorm.DB, demoAPIKey string, cp crypto.CryptoProvider) error {
	if demoAPIKey == "" {
		return errors.New("demo api key is empty")
	}

	var realProviders int64
	if err := db.Model(&model.Provider{}).Where("adapter_type <> ?", "mock").Count(&realProviders).Error; err != nil {
		return fmt.Errorf("demo seed: check providers: %w", err)
	}
	if realProviders > 0 {
		slog.Warn("demo mode seeding a public mock-only key alongside existing real providers", "real_providers", realProviders)
	}

	keyHash := cp.HashHex([]byte(demoAPIKey))
	prefix := demoKeyPrefix
	hashAlgo := string(cp.Algorithms().Hash)
	allowedModels, _ := json.Marshal(demoModels)
	allowedRoutes, _ := json.Marshal([]string{"anthropic", "openai"})

	return db.Transaction(func(tx *gorm.DB) error {
		// Provider (idempotent by name)
		var provider model.Provider
		err := tx.Where("name = ?", demoProviderName).First(&provider).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			provider = model.Provider{
				Name:        demoProviderName,
				DisplayName: "Mock (Demo)",
				AdapterType: "mock",
				BaseURL:     "",     // mock needs none
				APIKey:      "mock", // column is NOT NULL; mock adapter ignores it
				Status:      1,
			}
			if err := tx.Create(&provider).Error; err != nil {
				return fmt.Errorf("demo seed: create provider: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("demo seed: query provider: %w", err)
		} else if provider.OrgID != nil {
			// Starts before the boot backfill stopped touching providers claimed
			// the demo provider for the default organization, which took the mock
			// models away from every other organization. The demo is
			// deployment-wide, so the provider goes back to the platform.
			if err := tx.Model(&provider).Update("org_id", nil).Error; err != nil {
				return fmt.Errorf("demo seed: release provider: %w", err)
			}
		}

		// Models (idempotent: skip names that already exist under this provider)
		for _, mName := range demoModels {
			var cnt int64
			if err := tx.Model(&model.ProviderModel{}).Where("provider_id = ? AND model_name = ?", provider.ID, mName).Count(&cnt).Error; err != nil {
				return fmt.Errorf("demo seed: check model: %w", err)
			}
			if cnt > 0 {
				continue
			}
			m := model.ProviderModel{
				ProviderID:    provider.ID,
				ModelName:     mName,
				ProviderModel: mName,
				Status:        1,
			}
			if err := tx.Create(&m).Error; err != nil {
				return fmt.Errorf("demo seed: create model: %w", err)
			}
		}

		// API key + hash (idempotent by key_prefix; the hash rotates when the
		// configured/generated demo key changes, so updating DEMO_API_KEY in
		// .env — or an auto-generated key after a wiped system_settings —
		// takes effect instead of silently keeping the old hash)
		var existingKey model.APIKey
		err = tx.Where("key_prefix = ?", prefix).First(&existingKey).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			key := model.APIKey{
				Name:          "demo (mock-only)",
				KeyHash:       keyHash,
				KeyPrefix:     prefix,
				Status:        1,
				AllowedModels: allowedModels,
				AllowedRoutes: allowedRoutes,
				CreatedBy:     "demo",
			}
			if err := tx.Create(&key).Error; err != nil {
				return fmt.Errorf("demo seed: create api key: %w", err)
			}
			hashRecord := model.APIKeyHash{
				KeyHash:   keyHash,
				KeyPrefix: prefix,
				HashAlgo:  hashAlgo,
				IsPrimary: true,
				APIKeyID:  key.ID,
			}
			if err := tx.Create(&hashRecord).Error; err != nil {
				return fmt.Errorf("demo seed: create hash record: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("demo seed: query api key: %w", err)
		} else if existingKey.KeyHash != keyHash {
			if err := tx.Model(&model.APIKey{}).Where("id = ?", existingKey.ID).
				Update("key_hash", keyHash).Error; err != nil {
				return fmt.Errorf("demo seed: rotate api key hash: %w", err)
			}
			if err := tx.Model(&model.APIKeyHash{}).Where("key_prefix = ?", prefix).
				Updates(map[string]any{
					"key_hash":  keyHash,
					"hash_algo": hashAlgo,
				}).Error; err != nil {
				return fmt.Errorf("demo seed: rotate hash record: %w", err)
			}
			slog.Info("demo key rotated", "key_prefix", prefix)
		}
		return nil
	})
}
