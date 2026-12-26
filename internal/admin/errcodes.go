package admin

// Error codes for admin API responses.
// Returned in the "error_code" JSON field alongside the human-readable "error" field.
// Frontend maps these to i18n keys via api.<error_code>.
const (
	// Common validation
	ErrInvalidID      = "invalid_id"
	ErrInvalidRequest = "invalid_request"
	ErrNotFound       = "not_found"
	ErrConflict       = "conflict"

	// Billing currency is write-once (fixed at first install)
	ErrBillingCurrencyLocked = "billing_currency_locked"

	// Auth / permission
	ErrForbidden               = "forbidden"
	ErrInsufficientPermissions = "insufficient_permissions"
	ErrAdminRequired           = "admin_required"
	ErrAccessDenied            = "access_denied"
	ErrInvalidCredentials      = "invalid_credentials"
	ErrTokenGenerationFailed   = "token_generation_failed"
	ErrOrgContextRequired      = "org_context_required"

	// Keys
	ErrKeyNotFound         = "key_not_found"
	ErrBudgetPeriodInvalid = "budget_period_invalid"
	ErrBudgetNegative      = "budget_negative"
	ErrGraceHoursNegative  = "grace_hours_negative"

	// Projects, applications and cost centers, and the key filing under them
	ErrCostCenterNotFound     = "cost_center_not_found"
	ErrProjectNotFound        = "project_not_found"
	ErrApplicationNotFound    = "application_not_found"
	ErrCostCenterUnavailable  = "cost_center_unavailable"
	ErrProjectUnavailable     = "project_unavailable"
	ErrApplicationUnavailable = "application_unavailable"
	ErrCostCenterNameExists   = "cost_center_name_exists"
	ErrProjectNameExists      = "project_name_exists"
	ErrApplicationNameExists  = "application_name_exists"
	ErrProjectInUse           = "project_in_use"
	ErrApplicationInUse       = "application_in_use"
	ErrFilingMismatch         = "filing_mismatch"
	// A project's owner must be an active user of its organization.
	ErrOwnerUnavailable = "owner_unavailable"

	// Budget
	ErrAlertNotFound         = "alert_not_found"
	ErrThresholdRange        = "threshold_range"
	ErrBudgetTargetReq       = "budget_target_required"
	ErrBudgetTargetMutual    = "budget_target_mutual"
	ErrWebhookURLInvalid     = "webhook_url_invalid"
	ErrWebhookURLInternal    = "webhook_url_internal"
	ErrCalibrationInProgress = "calibration_in_progress"

	// Users
	ErrUserNotFound           = "user_not_found"
	ErrUserExists             = "user_exists"
	ErrInvalidRoleID          = "invalid_role_id"
	ErrOnlyAdminAssignRole    = "only_admin_assign_role"
	ErrCannotDemoteLastAdmin  = "cannot_demote_last_admin"
	ErrCannotDisableLastAdmin = "cannot_disable_last_admin"
	ErrCannotDeleteSelf       = "cannot_delete_self"
	ErrCannotDeleteLastAdmin  = "cannot_delete_last_admin"
	ErrOldPasswordRequired    = "old_password_required"
	ErrIncorrectOldPassword   = "incorrect_old_password"
	ErrPasswordTooShort       = "password_too_short"
	ErrPasswordTooLong        = "password_too_long"
	ErrPasswordUnchanged      = "password_unchanged"
	ErrPasswordNotSet         = "password_not_set"

	// SSRF allowlist (B5)
	ErrSsrfAllowlistInvalid = "ssrf_allowlist_invalid"

	// Sensitive-operation re-authentication (B5)
	ErrReauthInvalidCode       = "reauth_invalid"
	ErrReauthRateLimitedCode   = "reauth_rate_limited"
	ErrReauthUnavailableCode   = "reauth_unavailable"
	ErrReauthRedisRequiredCode = "reauth_redis_required"
	ErrReauthTokenCode         = "reauth_required"

	// Providers
	ErrProviderURLInvalid = "provider_url_invalid"
	ErrProviderHasModels  = "provider_has_models"
	ErrProviderExists     = "provider_exists"
	// A channel registered by a compute source's sync (docs/design/compute-pool-adapter.md):
	// its fields follow the platform, so the admin API does not edit or delete it.
	ErrProviderManaged = "provider_managed"

	// Plan pools (Coding / Token Plan account pools). An unknown plan_preset
	// is a provider-write validation error (invalid_request), not its own code.
	ErrPlanModeDisabled         = "plan_mode_disabled"
	ErrAccountNotFound          = "account_not_found"
	ErrAccountNameExists        = "account_name_exists"
	ErrAccountKeyDuplicate      = "account_key_duplicate"
	ErrQuotaConfigInvalid       = "quota_config_invalid"
	ErrUpstreamHeaderForbidden  = "upstream_header_forbidden"
	ErrUpstreamHeaderInvalid    = "upstream_header_invalid"
	ErrWildcardRequiresPlanPool = "wildcard_requires_plan_pool"

	// Models
	ErrPricesNegative         = "prices_negative"
	ErrInvalidRoutingStrategy = "invalid_routing_strategy"
	ErrModelImmutableFields   = "model_immutable_fields"
	ErrModelExtensionInvalid  = "model_extension_invalid"
	ErrModelMappingExists     = "model_mapping_exists"

	// System settings
	ErrCircuitBreakerThreshold = "circuit_breaker_threshold"
	ErrCircuitBreakerDuration  = "circuit_breaker_duration"
	ErrRetryBudgetRange        = "retry_budget_range"

	// Debug
	ErrEntryNotFound = "entry_not_found"

	// License — Import/Activate error codes moved to Commercial overlay

	// Teams
	ErrTeamNotFound              = "team_not_found"
	ErrUserAlreadyInTeam         = "user_already_in_team"
	ErrTeamMemberExists          = "team_member_exists"
	ErrCannotRemoveLastTeamAdmin = "cannot_remove_last_team_admin"

	// Roles
	ErrRoleNotFound              = "role_not_found"
	ErrInvalidRoleName           = "invalid_role_name"
	ErrInvalidDisplayName        = "invalid_display_name"
	ErrAdminCorePermission       = "admin_core_permission"
	ErrAdminCorePermissionRemove = "admin_core_permission_remove"
	ErrSystemRoleDelete          = "system_role_delete"
	ErrRoleHasUsers              = "role_has_users"
	ErrRoleNameDuplicate         = "role_name_duplicate"

	// Insight
	ErrInsightNotFound  = "insight_not_found"
	ErrActionNotFound   = "action_not_found"
	ErrActionNotPending = "action_not_pending"
	ErrAlreadyProcessed = "already_processed"
	ErrInvalidScope     = "invalid_scope"
	ErrInvalidScenario  = "invalid_scenario"

	// Budget workflow
	ErrTargetNotFound          = "target_not_found"
	ErrRequestNotFound         = "request_not_found"
	ErrRequestNotPending       = "request_not_pending"
	ErrRequestAlreadyProcessed = "request_already_processed"
	ErrInvalidReviewAction     = "invalid_review_action"
	ErrOwnTeamOnly             = "own_team_only"
	ErrOwnTeamKeysOnly         = "own_team_keys_only"
	ErrTargetTypeInvalid       = "target_type_invalid"
	ErrTargetIDInvalid         = "target_id_invalid"

	// Guardrails
	ErrInvalidGuardrailType   = "invalid_guardrail_type"
	ErrInvalidConfig          = "invalid_config"
	ErrInvalidDirection       = "invalid_direction"
	ErrInvalidSeverity        = "invalid_severity"
	ErrInvalidAction          = "invalid_action"
	ErrRuleNotFound           = "rule_not_found"
	ErrReferencedRuleNotFound = "referenced_rule_not_found"
	ErrInvalidChannels        = "invalid_channels"
	ErrCooldownRange          = "cooldown_range"
	ErrInvalidTimeFormat      = "invalid_time_format"
	ErrInvalidGranularity     = "invalid_granularity"

	// Cache
	ErrModelNameRequired  = "model_name_required"
	ErrCacheStatsFailed   = "cache_stats_failed"
	ErrCacheTTLRange      = "cache_ttl_range"
	ErrEmbeddingsTTLRange = "embeddings_ttl_range"

	// Unknown-param census (unmodeled request fields and beta tokens)
	ErrUnknownParamsUnavailable = "unknown_params_unavailable"
	ErrUnknownParamsDaysRange   = "unknown_params_days_range"

	// Secret / encryption
	ErrEncryptionNotEnabled = "encryption_not_enabled"

	// Setup wizard
	ErrSetupStatusInvalid = "setup_status_invalid"
	ErrTimezoneInvalid    = "timezone_invalid"
	ErrTimezoneLocked     = "timezone_locked"
	ErrBaseURLInvalid     = "base_url_invalid"

	// File / upload
	ErrFailedReadFile = "failed_read_file"

	// Playground
	ErrModelRequired           = "model_required"
	ErrMessagesRequired        = "messages_required"
	ErrTooManyMessages         = "too_many_messages"
	ErrNoRouteForModel         = "no_route_for_model"
	ErrNoImageProvider         = "no_image_provider"
	ErrNoAudioProvider         = "no_audio_provider"
	ErrStreamingNotSupported   = "streaming_not_supported"
	ErrUnexpectedResponse      = "unexpected_response"
	ErrFileRequired            = "file_required"
	ErrAudioTooLarge           = "audio_too_large"
	ErrTTSFailed               = "tts_failed"
	ErrFailedProcessAudio      = "failed_process_audio"
	ErrNoVideoProvider         = "no_video_provider"
	ErrVideoTooLarge           = "video_too_large"
	ErrVideoTaskFailed         = "video_task_failed"
	ErrVideoTaskTimeout        = "video_task_timeout"
	ErrVideoTaskNotFound       = "video_task_not_found"
	ErrEncryptionNotConfigured = "encryption_not_configured"

	// License import/activate (used by Commercial overlay)
	ErrNoFileUploaded             = "no_file_uploaded"
	ErrEmptyLicense               = "empty_license"
	ErrInvalidLicense             = "invalid_license"
	ErrFingerprintMismatch        = "fingerprint_mismatch"
	ErrLicenseExpired             = "license_expired"
	ErrLicenseKeyRequired         = "license_key_required"
	ErrLicenseServerNotConfigured = "license_server_not_configured"
	ErrActivationFailed           = "activation_failed"
)
