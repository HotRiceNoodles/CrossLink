package admin

import (
	"context"
	"log/slog"

	"github.com/crosslink/internal/captcha"
	"github.com/crosslink/internal/middleware"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// loginUnderStepUp reports whether the account this login names has failed
// often enough, from all addresses together, to be asked for a captcha while
// the gate is off for everyone else. The per-address limits do not see
// someone who sends every guess from another address; the account's own
// count does. Nothing is locked: the real owner gets in by solving one.
// Without a captcha provider there is nothing to ask for — the guessing is
// logged instead, once per account and window.
func loginUnderStepUp(c *gin.Context, gate *captcha.Gate, username string) bool {
	failures := middleware.LoginAccountFailures(c)
	if failures < middleware.LoginAccountStepUpAfter || (gate != nil && gate.Enabled()) {
		return false
	}
	if !gate.Available() {
		if failures == middleware.LoginAccountStepUpAfter {
			slog.Warn("login: one account keeps failing from several addresses and no captcha provider is configured to ask it for one",
				"username", username, "failures", failures)
		}
		return false
	}
	return true
}

// loginUnderStepUpFor is loginUnderStepUp for an account named on its own:
// the captcha issue route asks, with ?username=, whether to hand out a
// challenge although the gate is off.
func loginUnderStepUpFor(gate *captcha.Gate, rdb *redis.Client, username string) bool {
	return gate.Available() && !gate.Enabled() && username != "" &&
		middleware.LoginFailuresForAccount(context.Background(), rdb, username) >= middleware.LoginAccountStepUpAfter
}
