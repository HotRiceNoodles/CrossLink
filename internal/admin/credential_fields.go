package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crosslink/internal/model"
)

// The lifecycle part of an admin write to a provider or an account
// (migration 000140): when the credential or the plan expires, and how often
// the key is meant to be rotated. These fields are optional in a way plain
// pointers cannot express — a write that leaves them out keeps the stored
// value, a write that sends null clears it — so they arrive raw.
type lifecyclePatch struct {
	ExpiresAt          json.RawMessage `json:"expires_at"`
	RotationPeriodDays json.RawMessage `json:"rotation_period_days"`
}

// errLifecycleInput rejects a malformed lifecycle field.
var errLifecycleInput = errors.New("invalid lifecycle field")

// applyLifecycleTo merges the patch into lc. A changed expiry or cadence
// drops the matching "already reminded" mark, so the reminders start over for
// the new dates, and a cadence recorded on a never-rotated credential starts
// counting from now. It is a method so an input struct that embeds
// lifecyclePatch reads as "apply what was sent".
func (p lifecyclePatch) applyLifecycleTo(lc *model.CredentialLifecycle) error {
	if err := p.apply(lc); err != nil {
		return err
	}
	lc.AnchorRotation(time.Now().UTC())
	return nil
}

func (p lifecyclePatch) apply(lc *model.CredentialLifecycle) error {
	if raw := p.ExpiresAt; len(raw) > 0 {
		next, err := parseOptionalTime(raw)
		if err != nil {
			return fmt.Errorf("%w: expires_at must be an RFC3339 time or null", errLifecycleInput)
		}
		if !sameInstant(lc.ExpiresAt, next) {
			lc.ExpiresAt, lc.ExpiryRemindedAt = next, nil
		}
	}
	if raw := p.RotationPeriodDays; len(raw) > 0 {
		n, err := parseOptionalInt(raw)
		if err != nil {
			return fmt.Errorf("%w: rotation_period_days must be an integer or null", errLifecycleInput)
		}
		if n != nil && (*n < model.MinRotationPeriodDays || *n > model.MaxRotationPeriodDays) {
			return fmt.Errorf("%w: rotation_period_days must be %d-%d", errLifecycleInput, model.MinRotationPeriodDays, model.MaxRotationPeriodDays)
		}
		if !sameInt(lc.RotationPeriodDays, n) {
			lc.RotationPeriodDays, lc.RotationRemindedAt = n, nil
		}
	}
	return nil
}

// parseOptionalTime reads an RFC3339 timestamp; JSON null and an empty string
// both mean "none". A calendar date (YYYY-MM-DD) is read as midnight UTC, the
// way a plan's expiry is usually written down.
func parseOptionalTime(raw json.RawMessage) (*time.Time, error) {
	var s *string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s == nil || *s == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, *s); err == nil {
		u := t.UTC()
		return &u, nil
	}
	if t, err := time.Parse("2006-01-02", *s); err == nil {
		u := t.UTC()
		return &u, nil
	}
	return nil, errLifecycleInput
}

func parseOptionalInt(raw json.RawMessage) (*int, error) {
	var n *int
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, err
	}
	return n, nil
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func sameInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
