package model

import "time"

// CredentialLifecycle is the expiry and rotation record of one upstream
// credential, embedded in Provider and ProviderAccount (migration 000140).
//
// expires_at is when the vendor stops honouring the credential — the day a
// Coding/Token Plan runs out on an account, the expiry of a vendor-issued key
// on a provider. It only feeds reminders and the console: an expired account
// is not taken out of the pool, because a pool with one account would then
// have none, and the upstream's own refusal already parks it. rotation_period_days
// is the cadence the operator promised to rotate at; the next rotation is due
// rotated_at + period days. Both are advisory.
//
// prev_api_key is the key a rotation replaced, kept until prev_key_until:
// when the upstream rejects the new key inside that window the gateway retries
// with this one, so a mistyped or not-yet-active key costs no request. It is
// stored exactly like api_key (an enc:// enc2:// or env:// reference) and is
// cleared once the window closes.
type CredentialLifecycle struct {
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	RotationPeriodDays *int       `json:"rotation_period_days,omitempty"`
	RotatedAt          *time.Time `json:"rotated_at,omitempty"`
	PrevAPIKey         string     `gorm:"not null;default:''" json:"-"`
	PrevKeyUntil       *time.Time `json:"-"`
	// PrevKeyUsedAt is the last time the previous key had to serve because the
	// new one was refused — the console's "the new key is not accepted yet".
	PrevKeyUsedAt *time.Time `json:"prev_key_used_at,omitempty"`
	// The three *RemindedAt marks are the reminder scanner's dedupe: when each
	// reason was last mailed for this credential.
	ExpiryRemindedAt   *time.Time `json:"-"`
	RotationRemindedAt *time.Time `json:"-"`
	RejectedRemindedAt *time.Time `json:"-"`
}

// MaxRotationPeriodDays is the longest rotation cadence an operator can
// record; MinRotationPeriodDays the shortest that still means "periodic".
const (
	MinRotationPeriodDays = 1
	MaxRotationPeriodDays = 3650
)

// NextRotationAt is when the next rotation falls due, or nil when the
// credential has no cadence or has never been rotated.
func (l CredentialLifecycle) NextRotationAt() *time.Time {
	if l.RotationPeriodDays == nil || l.RotatedAt == nil || *l.RotationPeriodDays <= 0 {
		return nil
	}
	at := l.RotatedAt.Add(time.Duration(*l.RotationPeriodDays) * 24 * time.Hour)
	return &at
}

// PrevKeyActive reports whether the previous key may still stand in for the
// current one at the given time.
func (l CredentialLifecycle) PrevKeyActive(now time.Time) bool {
	return l.PrevAPIKey != "" && l.PrevKeyUntil != nil && now.Before(*l.PrevKeyUntil)
}

// Rotate stamps a key change at now and parks the previous key for a grace
// window; grace 0 means the old key is dropped at once (a plain replacement).
// The marks a rotation resolves go with it: the rotation reminder, and the
// "new key refused" record of whichever rotation came before. The caller
// moves the key material (PrevAPIKey = the stored api_key) around this call.
func (l *CredentialLifecycle) Rotate(now time.Time, grace time.Duration) {
	l.RotatedAt = &now
	l.RotationRemindedAt, l.RejectedRemindedAt, l.PrevKeyUsedAt = nil, nil, nil
	if grace > 0 {
		until := now.Add(grace)
		l.PrevKeyUntil = &until
		return
	}
	l.PrevKeyUntil, l.PrevAPIKey = nil, ""
}

// AnchorRotation starts the rotation clock for a cadence that has none yet: a
// credential that has never been rotated counts its period from the moment
// the cadence was recorded. Called after a lifecycle edit.
func (l *CredentialLifecycle) AnchorRotation(now time.Time) {
	if l.RotationPeriodDays != nil && l.RotatedAt == nil {
		l.RotatedAt = &now
	}
}

// CallerScope is who is asking: the organization, team and project behind a
// request, read from its API key at the gateway. A zero field means the call
// has no such owner (a key without a team, a playground call with no key).
type CallerScope struct {
	OrgID     int64
	TeamID    int64
	ProjectID int64
}
