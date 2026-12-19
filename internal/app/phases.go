package app

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/crosslink/internal/admin"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	"gorm.io/gorm"
)

// buildAuth validates the bootstrap credentials (admin and the gateway root
// key) and seeds admin user + permissions.
//
// Order matters: every fail-closed check runs BEFORE LoadAdminPassword
// persists anything. LoadAdminPassword writes the config password's hash to
// system_settings on first boot; running it first would persist a known
// default (admin123) and then exit — leaving a boot loop where the operator
// "fixes" CL_ADMIN_PASSWORD but the already-persisted hash keeps the default
// password active.
func buildAuth(db *gorm.DB, cfg *config.Config) {
	if cfg.Admin.IsDefaultJWTSecret() {
		slog.Error("insecure JWT secret detected: change admin.jwt_secret in config or set CL_ADMIN_JWT_SECRET env var")
		os.Exit(1)
	}
	if cfg.Admin.IsJWTSecretInsecure() {
		slog.Error("JWT secret must be at least 32 characters", "length", len(cfg.Admin.JWTSecret))
		os.Exit(1)
	}
	if cfg.Admin.IsDefaultPassword() {
		slog.Error("insecure default admin password detected: change admin.password in config or set CL_ADMIN_PASSWORD env var")
		os.Exit(1)
	}
	if cfg.Gateway.IsDefaultAuthKey() {
		slog.Error("insecure default gateway auth key detected: change gateway.auth_key in config or set CL_GATEWAY_AUTH_KEY env var (empty disables this credential)")
		os.Exit(1)
	}
	admin.LoadAdminPassword(db, &cfg.Admin)
	ensureAdminUser(db, &cfg.Admin)
	ensureDefaultOrganization(db)
	syncAdminPermissions(db)
	syncSystemRolePermissions(db)
}

// systemRolePermissions defines the minimum permissions each non-admin system role should have.
// When new ValidActions are added that should be auto-assigned to a system role, add them here.
var systemRolePermissions = map[string][]string{
	model.RoleMember: {
		"system:password",
		"license:view",
		"mcp:list",
		"mcp:view",
	},
	model.RoleViewer: {
		"license:view",
		"mcp:list",
		"mcp:view",
	},
	// The summary viewer's whole grant, kept whole at every start: the role row
	// is seeded by migration 000142, and an edition that predates a later
	// aggregate action still hands it over once the instance is upgraded.
	model.RoleSummaryViewer: {
		"usage:stats",
		"datalens:view",
		"system:password",
	},
}

func syncSystemRolePermissions(db *gorm.DB) {
	for roleName, requiredActions := range systemRolePermissions {
		var role model.Role
		if err := db.Where("name = ? AND is_system = ?", roleName, true).First(&role).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			log.Printf("[role-sync] error finding role %s: %v", roleName, err)
			continue
		}

		var existing []model.RolePermission
		db.Where("role_id = ?", role.ID).Find(&existing)
		existingSet := make(map[string]bool, len(existing))
		for _, p := range existing {
			existingSet[p.Action] = true
		}

		for _, action := range requiredActions {
			if !existingSet[action] {
				db.Create(&model.RolePermission{RoleID: role.ID, Action: action})
			}
		}
	}
}

// SecretsBundle holds the outputs of buildSecrets.
type SecretsBundle struct {
	SecretResolver *secret.SecretResolver
	EncStore       *secret.EncryptedDBStore
	ActiveKeyPtr   *string
	CleanupCancel  context.CancelFunc
}

// buildSecrets initializes secret resolver, encryption store, and background key watcher.
func buildSecrets(db *gorm.DB, cfg *config.Config, ext *Extensions, cp crypto.CryptoProvider, rdb *redis.Client) *SecretsBundle {
	// Initialize SecretResolver
	secretResolver := secret.NewSecretResolver(cfg.SecretManager.CacheTTL)
	secretResolver.Register(secret.NewEnvSecretStore())
	// An external key manager is reached through a reference's scheme like the built-in stores
	// (vault://…), so it has to be in place before anything resolves a stored secret.
	if ext.ExtraSecretStores != nil {
		ext.ExtraSecretStores(secretResolver)
	}

	// Resolve active key + construct store via the shared helper.
	encStore, activeKey, err := secret.InitActiveEncryptionWithPrevious(db, cfg.SecretManager.EncryptionKey, cfg.SecretManager.PreviousEncryptionKey, cp)
	if err != nil {
		slog.Error("no valid encryption key available, encrypted secrets are inaccessible", "error", err)
		os.Exit(1)
	}
	activeKeyPtr := &activeKey

	if encStore != nil {
		secretResolver.Register(encStore)
		secretResolver.Register(encStore.AsV2())
		if ext.MCPEncSetter != nil {
			ext.MCPEncSetter(encStore)
		}
		// A stored value the key cannot open means the configured key is not the one the data was
		// written with. Say so before anything fails in a less obvious way (a provider skipped
		// with a warning, a mail password kept at its baseline).
		if undecryptable, err := secret.UndecryptableRows(db, encStore); err != nil {
			slog.Warn("could not check the stored secrets against the encryption key", "error", err)
		} else if len(undecryptable) > 0 {
			slog.Error("stored secrets cannot be decrypted with the active encryption key", "undecryptable", undecryptable, "hint", "restore the key the data was written with (CL_ENCRYPTION_KEY, or the previous key in CL_PREVIOUS_ENCRYPTION_KEY), or enter the secret again on those rows; `crosslink -rotate-encryption-key -dry-run` lists them")
		}
		encryptLatePlaintext(db, encStore)

		// The configuration is where the key lives. A copy the database still holds goes away
		// once the configuration provably carries the same key; until then it is what this
		// instance runs on, and the operator is told so.
		cfgKey, cfgPrevious := cfg.SecretManager.EncryptionKey, cfg.SecretManager.PreviousEncryptionKey
		if active, retired, err := secret.ReleaseDBKeyCopy(db, cfgKey, cfgPrevious); err != nil {
			slog.Warn("could not release the master key copies recorded in the database", "error", err)
		} else if active || retired {
			slog.Info("master key copies removed from the database: the configuration holds the key", "active", active, "retired", retired)
		}
		if info := secret.DescribeKey(db, cfgKey, cfgPrevious, activeKey); info.Source == secret.KeySourceDatabase {
			slog.Warn("the master key in use is recorded in the database, next to the secrets it protects: a database dump would reveal them all",
				"config_key_differs", cfgKey != "",
				"hint", "rotate with `crosslink -rotate-encryption-key`, set CL_ENCRYPTION_KEY to the new key and restart; the instance then removes the database copy by itself")
		}
	} else {
		slog.Warn("no encryption key configured (CL_ENCRYPTION_KEY), provider secrets stored as plaintext")
	}

	cleanupCtx, cleanupCancel := context.WithCancel(context.Background())

	// Background key watcher: polls the encryption_key row every 30s. It serves the deployments
	// that still record their key in the database — when one instance rotates it, the others pick
	// it up without a restart. A deployment that keeps its key in its configuration has no row to
	// watch and restarts its instances after a rotation instead. Every tick also retries failed
	// secret migrations and encrypts plaintext secrets that arrived late. A keyless boot has
	// nothing to watch: it takes its key from the configuration at the next start.
	if encStore != nil {
		go runEncryptionWatcher(cleanupCtx, db, secretResolver, encStore, activeKeyPtr, 30*time.Second)
	}

	return &SecretsBundle{
		SecretResolver: secretResolver,
		EncStore:       encStore,
		ActiveKeyPtr:   activeKeyPtr,
		CleanupCancel:  cleanupCancel,
	}
}

// runEncryptionWatcher is the background loop behind buildSecrets: when the key recorded in the
// database changes — another instance rotated it — the store built at startup is re-keyed in place.
func runEncryptionWatcher(ctx context.Context, db *gorm.DB, secretResolver *secret.SecretResolver, encStore *secret.EncryptedDBStore, activeKeyPtr *string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var watchKey model.SystemSetting
		if result := db.Where("system_settings.key = ?", secret.KeyEncryption).First(&watchKey); result.Error == nil && watchKey.Value != "" && watchKey.Value != *activeKeyPtr {
			if err := encStore.SetMasterKey(watchKey.Value); err == nil {
				// The key held until now opens everything written before the rotation, by this
				// instance or by one that has not reloaded yet: keep it as the fallback unless
				// the rotation recorded one.
				previous := secret.PreviousKey(db, "", watchKey.Value)
				if previous == "" {
					previous = *activeKeyPtr
				}
				if err := encStore.SetPreviousKeys([]string{previous}); err != nil {
					slog.Warn("previous encryption key is invalid, values left under it will not decrypt", "error", err)
				}
				*activeKeyPtr = watchKey.Value
				secretResolver.InvalidateCache()
				slog.Info("encryption key reloaded from DB (changed by another instance)")
			}
		}

		// Retry failed secret migrations / encrypt late-arriving plaintext.
		encryptLatePlaintext(db, encStore)
	}
}

// encryptLatePlaintext encrypts plaintext secrets that arrived after the startup pass — a row
// written straight to the database, an import. It covers the providers and the accounts of their
// plan pools; the result is logged, never fatal: the next tick tries again.
func encryptLatePlaintext(db *gorm.DB, encStore *secret.EncryptedDBStore) {
	for _, pass := range []struct {
		scope string
		run   func() (*secret.MigrationResult, error)
	}{
		{"providers", func() (*secret.MigrationResult, error) { return secret.MigratePlaintextSecrets(db, encStore) }},
		{"plan-pool accounts", func() (*secret.MigrationResult, error) { return secret.MigratePlaintextAccountSecrets(db, encStore, 0) }},
	} {
		result, err := pass.run()
		switch {
		case err != nil:
			slog.Warn("secret migration encountered errors", "scope", pass.scope, "error", err)
		case len(result.Failed) > 0:
			slog.Warn("secret migration had partial failures", "scope", pass.scope, "failed", result.Failed)
		case result.Migrated > 0:
			slog.Info("secret migration completed", "scope", pass.scope, "migrated", result.Migrated)
		}
	}
}

func ensureDefaultOrganization(db *gorm.DB) {
	var org model.Organization
	if err := db.Where("name = ?", "default").First(&org).Error; err != nil {
		org = model.Organization{
			Name:        "default",
			DisplayName: "Default Organization",
			Status:      1,
		}
		if err := db.Create(&org).Error; err != nil {
			slog.Error("failed to create default organization", "error", err)
			os.Exit(1)
		}
		slog.Info("created default organization", "id", org.ID)
	}
	// Always run backfill — idempotent (WHERE org_id IS NULL)
	var adminUser model.User
	db.Where("role_id = (SELECT id FROM roles WHERE name = ?)", model.RoleAdmin).First(&adminUser)
	backfillOrgID(db, org.ID, adminUser.ID)
}

func backfillOrgID(db *gorm.DB, defaultOrgID int64, adminUserID int64) {
	db.Model(&model.Team{}).Where("org_id IS NULL AND deleted_at IS NULL").Update("org_id", defaultOrgID)
	db.Model(&model.APIKey{}).Where("org_id IS NULL AND deleted_at IS NULL").Update("org_id", defaultOrgID)
	// Providers are not backfilled: an unset org_id is the steady state of a
	// platform-level provider, which every organization's catalog includes
	// (ProviderModelRepo.FindByModelName). Claiming it for the default org on
	// every start took each platform-level provider — the demo mock included —
	// away from every other organization at the next restart ("no provider
	// found for model"). Providers that predate the organizations were claimed
	// by migration 000047.
	db.Model(&model.Role{}).Where("is_system = false AND org_id IS NULL AND deleted_at IS NULL").Update("org_id", defaultOrgID)
	// Non-admin users get org_id
	db.Model(&model.User{}).Where("org_id IS NULL AND id != ? AND deleted_at IS NULL", adminUserID).Update("org_id", defaultOrgID)
	// Register as org members the non-admin users that belong to no other
	// organization. It used to be all of them, on every start: a restart then
	// made the members of every other organization members of the default one
	// as well, and "user already belongs to another organization" — read off
	// any membership — refused every account that belonged to none.
	var users []model.User
	db.Where("id != ? AND deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM organization_members om WHERE om.user_id = users.id AND om.org_id <> ? AND om.deleted_at IS NULL)",
		adminUserID, defaultOrgID).Find(&users)
	for _, u := range users {
		db.FirstOrCreate(&model.OrgMember{}, model.OrgMember{OrgID: defaultOrgID, UserID: u.ID})
	}
	// Phase 2 tables
	db.Model(&model.BudgetAlert{}).Where("org_id IS NULL AND deleted_at IS NULL").Update("org_id", defaultOrgID)
	// Phase 4 small tables
	db.Exec("UPDATE insights SET org_id = ? WHERE org_id IS NULL", defaultOrgID)
	db.Exec("UPDATE optimization_actions SET org_id = ? WHERE org_id IS NULL", defaultOrgID)
	db.Exec("UPDATE budget_recommendations SET org_id = ? WHERE org_id IS NULL", defaultOrgID)
	db.Exec("UPDATE budget_requests SET org_id = ? WHERE org_id IS NULL", defaultOrgID)
	db.Exec("UPDATE budget_snapshots SET org_id = ? WHERE org_id IS NULL", defaultOrgID)
	db.Exec("UPDATE mcp_servers SET org_id = ? WHERE org_id IS NULL AND deleted_at IS NULL", defaultOrgID)
	// F-9: usage_logs / mcp_tool_call_logs are EVENT logs — org_id is the
	// tenant OBSERVED at event time, and NULL is a legitimate observation
	// (unauthenticated / config-key traffic). The former boot-time backfill
	// force-stamped every NULL row to the default org on EVERY start,
	// mis-attributing global events to org 1 and corrupting per-tenant
	// reporting (verified live: two boots flipped 381k+193k rows; its
	// UPDATE..LIMIT batching was also invalid on PostgreSQL). Event logs are
	// therefore NEVER auto-backfilled; historical re-attribution, if ever
	// wanted, must be an explicit operator action with a defined scope.
}
