package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
)

// ClassifiedError is the outcome of classifying an upstream error.
type ClassifiedError struct {
	ErrorType  provider.ErrorType
	Persistent bool
	Scope      string // "account"|"model" — from the matched rule; empty when not persistent
	RuleID     int64  // id of the matched rule; 0 when no rule matched
	// RequestRejection: the upstream's verdict is on the request itself, not
	// on this route — a malformed prompt, an unknown parameter, an id the
	// client made up (provider.RequestRejection). It says nothing about the
	// provider's health and the next node would judge the same request the
	// same way, so the engine records nothing for it and goes no further.
	RequestRejection bool
	// Failover: the verdict is on this node's model rather than on the request
	// as such — a prompt over this model's context window (see
	// provider.ContextLengthRejected). The next node may well carry it, so
	// nothing is recorded for it either, but the chain moves on.
	Failover bool
	// ProxyPage: the route answered a page, not an API verdict — a proxy's or
	// a WAF's block notice on a 400 or a 403 (provider.ProxyPage). It counts
	// toward the route's transient failures, never as a one-strike circuit,
	// and the chain moves on: the next node is not behind that proxy.
	ProxyPage bool
	// plan is the plan-pool verdict for an account route (planFailureOf):
	// which cooldown the failure implies. Zero on every other route.
	plan planFailure
}

// noHealthVerdict reports a failure that says nothing about the route's
// health and that no quota rule or plan pattern claimed as an account fact:
// the engine records nothing for it. RequestRejection ends the chain;
// Failover moves it on.
func (c ClassifiedError) noHealthVerdict() bool {
	return c.plan.Class == "" && (c.RequestRejection || c.Failover)
}

// ruleView is the in-memory representation of an enabled error_classification_rule.
type ruleView struct {
	ID             int64
	MatchField     string // status|code|type|message
	Pattern        string
	ProviderType   *string // nil = global
	Scope          string  // account|model
	Classification string  // quota (persistent); transient reserved
	Priority       int
}

// matches reports whether the rule applies to the given provider error.
// status/code/type are matched exactly (case-insensitive); message is substring.
func (r ruleView) matches(adapterType string, pe *provider.ProviderError) bool {
	if r.ProviderType != nil && *r.ProviderType != adapterType {
		return false
	}
	switch r.MatchField {
	case "code":
		return pe.Code != "" && strings.EqualFold(pe.Code, r.Pattern)
	case "type":
		return pe.Type != "" && strings.EqualFold(pe.Type, r.Pattern)
	case "status":
		return strconv.Itoa(pe.StatusCode) == r.Pattern
	case "message":
		return r.Pattern != "" && strings.Contains(strings.ToLower(pe.Message), strings.ToLower(r.Pattern))
	default:
		return false
	}
}

// ruleLoader provides enabled rules already mapped to ruleView.
type ruleLoader interface {
	ListEnabled(context.Context) ([]ruleView, error)
}

// ErrorRuleLister is implemented by *repository.ErrorRuleRepo.
type ErrorRuleLister interface {
	ListEnabled(context.Context) ([]model.ErrorClassificationRule, error)
}

type ruleLoaderFunc func(context.Context) ([]ruleView, error)

func (f ruleLoaderFunc) ListEnabled(ctx context.Context) ([]ruleView, error) { return f(ctx) }

// AdaptErrorRuleLoader wraps a model-returning repo into the classifier's ruleLoader.
func AdaptErrorRuleLoader(repo ErrorRuleLister) ruleLoader {
	return ruleLoaderFunc(func(ctx context.Context) ([]ruleView, error) {
		ms, err := repo.ListEnabled(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]ruleView, len(ms))
		for i, m := range ms {
			out[i] = ruleView{
				ID:             m.ID,
				MatchField:     m.MatchField,
				Pattern:        m.Pattern,
				ProviderType:   m.ProviderType,
				Scope:          m.Scope,
				Classification: m.Classification,
				Priority:       m.Priority,
			}
		}
		return out, nil
	})
}

// ErrorClassifier classifies upstream errors as persistent or transient using a
// TTL-cached rule table. On load failure the last-known-good set is retained
// (never cleared — clearing would make persistent errors degrade to transient and
// cause dead upstreams to be hammered).
type ErrorClassifier struct {
	loader   ruleLoader
	rules    atomic.Pointer[[]ruleView]
	interval time.Duration
}

func NewErrorClassifier(loader ruleLoader, interval time.Duration) *ErrorClassifier {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	c := &ErrorClassifier{loader: loader, interval: interval}
	if err := c.load(context.Background()); err != nil {
		slog.Error("error classifier initial load failed; rules empty until next refresh", "error", err)
	}
	return c
}

// Classify returns the classification for err. Non-*ProviderError errors (network,
// timeout, cancellation) are transient by default and never query the rule table.
// Rules are evaluated in tie-break order (priority ASC, specific before global,
// account before model, id ASC); the first quota match wins.
//
// Built-in deterministic 4xx (auth / not_found, and a 400 that names a
// missing model) are persistent for THIS provider row without needing a rule:
// the same request can never succeed against it (dead credential; provider
// lost or never had the model — catalog drift), but a different chain node
// may well serve it. Persistent makes the FallbackEngine fail over instead of
// surfacing the error (a chain that stopped dead on unknown-model was the
// filed bug) and opens the circuit one-strike. quota rules above still win
// where configured (they may re-scope). auth is account-scoped (credential
// is provider-wide), except a 403 that names no credential, which is
// model-scoped; not_found and a missing model are model-scoped (usually
// a per-model fact).
//
// The other 4xx are the upstream judging the request itself — including a
// plain 400, which used to be persistent too and let one client's malformed
// request open the model's circuit for everybody. That judgement is on the
// client to act on (provider.RequestRejection): nothing is recorded and the
// chain stops. A 400 still counts against the route when it blames the model
// (provider.ModelMissing — Zhipu's 1211, DeepSeek's "Model Not Exist"), which
// is the unknown-model case the filed bug was about.
//
// Two exceptions inside the verdicts on the request. A prompt that does not
// fit this model's context window (provider.ContextLengthRejected) is a fact
// about the model: nothing is recorded, but the chain moves on to a node with
// a larger window. And a 400 or a 403 whose body is not JSON is a page from
// something in front of the API — a proxy's or a WAF's block notice, which one
// client's payload may have tripped (provider.ProxyPage): it is no verdict at
// all, so it is not allowed to open a circuit at once, only to count like a
// transient failure, and the chain moves on to a node not behind that proxy.
func (c *ErrorClassifier) Classify(adapterType string, err error) ClassifiedError {
	var pe *provider.ProviderError
	if !errors.As(err, &pe) {
		return ClassifiedError{ErrorType: provider.ClassifyError(err)}
	}
	if p := c.rules.Load(); p != nil {
		for _, r := range *p {
			if r.Classification == "quota" && r.matches(adapterType, pe) {
				return ClassifiedError{ErrorType: provider.ErrorQuota, Persistent: true, Scope: r.Scope, RuleID: r.ID}
			}
		}
	}
	if provider.RequestRejection(pe) {
		if provider.ContextLengthRejected(pe) {
			return ClassifiedError{ErrorType: pe.ErrorType, Failover: true}
		}
		return ClassifiedError{ErrorType: pe.ErrorType, RequestRejection: true}
	}
	// A missing model spelled in plain text is still a missing model: the page
	// reading must not come first for it.
	if provider.ProxyPage(pe) && !provider.ModelMissing(pe) {
		return ClassifiedError{ErrorType: pe.ErrorType, ProxyPage: true}
	}
	switch pe.ErrorType {
	case provider.ErrorAuth:
		// A 401 is the credential's own refusal: account-wide. A 403 usually
		// is not — the key may use the account and still be denied this one
		// model (Anthropic's permission_error, OpenAI's "organization must be
		// verified to use the model", model gating on Bedrock and Vertex) —
		// so it parks the model unless the wording names the credential or the
		// account itself, the reading the plan-pool path gives the same
		// answer (genericPlanClass). One client's request to a model its key
		// may not use used to take every model of the provider off-line for
		// 30 minutes.
		scope := "account"
		if pe.StatusCode == http.StatusForbidden {
			words := pe.Message + " " + pe.Code + " " + pe.Type
			if !credentialWords.MatchString(words) && !accountForbiddenWords.MatchString(words) {
				scope = "model"
			}
		}
		return ClassifiedError{ErrorType: pe.ErrorType, Persistent: true, Scope: scope}
	case provider.ErrorNotFound:
		return ClassifiedError{ErrorType: pe.ErrorType, Persistent: true, Scope: "model"}
	case provider.ErrorBadRequest:
		if provider.ModelMissing(pe) {
			return ClassifiedError{ErrorType: pe.ErrorType, Persistent: true, Scope: "model"}
		}
	}
	return ClassifiedError{ErrorType: pe.ErrorType}
}

// load fetches rules, sorts them into tie-break order, and atomically swaps them in.
func (c *ErrorClassifier) load(ctx context.Context) error {
	rs, err := c.loader.ListEnabled(ctx)
	if err != nil {
		return err
	}
	sort.SliceStable(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		// specific (non-nil provider_type) before global (nil)
		ai := a.ProviderType != nil
		bj := b.ProviderType != nil
		if ai != bj {
			return ai // specific first
		}
		// account before model
		if a.Scope != b.Scope {
			return a.Scope == "account"
		}
		return a.ID < b.ID
	})
	c.rules.Store(&rs)
	return nil
}

// RunRefreshLoop periodically reloads rules until ctx is cancelled.
func (c *ErrorClassifier) RunRefreshLoop(ctx context.Context) {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.load(ctx); err != nil {
				slog.Error("error classifier refresh failed; keeping last-known-good rules", "error", err)
			}
		}
	}
}
