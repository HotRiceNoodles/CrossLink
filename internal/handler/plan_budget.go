package handler

import (
	"context"

	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// Budget and plan pools (docs/design/coding-token-plan-pool.md §8.4.2).
//
// A chain that starts pay-as-you-go reserves its price ceiling at admission,
// as it always did. A chain that starts in a plan pool reserves nothing: the
// plan is prepaid, and reserving the pay-as-you-go ceiling up front would
// refuse requests the pool can serve for free. The check moves to the moment
// the request actually overflows — the engine is about to try its first
// pay-as-you-go candidate — and is then an ordinary single reservation under
// the request's own id, so settlement, calibration and the reaper see the one
// leg they already know.

// reserveBudgetPlanAware is the admission-time half. It returns false (and has
// written the response) only when the request is refused; a pool-starting
// chain is never refused here.
func reserveBudgetPlanAware(c *gin.Context, budgetSvc *service.BudgetService, inputTokens, maxOutputTokens int, expanded []*router.RouteResult) bool {
	if budgetSvc == nil || len(expanded) == 0 {
		return true
	}
	if service.ChainStartsInPlanPool(expanded) {
		installOverflowGate(c, budgetSvc, inputTokens, maxOutputTokens)
		return true
	}
	return reserveBudgetCeilingExpanded(c, budgetSvc, inputTokens, maxOutputTokens, expanded)
}

// installOverflowGate carries the deferred reservation into the engine on the
// request context. The gate runs once, on the request goroutine, right before
// the first pay-as-you-go call; a closure over the gin.Context is therefore
// safe. A refusal comes back as the chain's FinalError and the handler writes
// the typed response — unlike admission, upstream work has already happened,
// so the call count is not refunded.
func installOverflowGate(c *gin.Context, budgetSvc *service.BudgetService, inputTokens, maxOutputTokens int) {
	if maxOutputTokens <= 0 {
		maxOutputTokens = defaultBudgetOutputTokens
	}
	priceMult := readPriceMultiplier(c)
	gate := service.OverflowGateFunc(func(ctx context.Context, remaining []*router.RouteResult) error {
		scopesVal, _ := c.Get("budget_scopes")
		scopes, _ := scopesVal.([]service.BudgetScope)
		if len(scopes) == 0 {
			return nil // no budget limits configured → nothing to reserve
		}
		// Only pay-as-you-go candidates cost money; plan accounts later in the
		// chain (a second pool behind the overflow) stay out of the estimate.
		var paid []*router.RouteResult
		for _, r := range remaining {
			if r != nil && !r.IsPlanPool {
				paid = append(paid, r)
			}
		}
		estimate := budgetCeilingEstimate(inputTokens, maxOutputTokens, paid)
		if estimate <= 0 {
			return nil // prices unknown/unmetered: ReportBudgetUsage bills the actual
		}
		res, exceededScope, err := budgetSvc.ReserveForRequestE(ctx, scopes, estimate*priceMult, c.GetString("request_id"))
		if err != nil {
			// Dependency outage, not a quota verdict — same typed 503 as the
			// admission-time variant, which also refunds what it reserved.
			c.Set("budget_enforcement_unavailable", true)
			return &service.OverflowBlockedError{Err: service.ErrOverflowEnforcementUnavailable}
		}
		if exceededScope != "" {
			c.Set("budget_exceeded", true)
			return &service.OverflowBlockedError{Scope: exceededScope, Err: service.ErrOverflowBudgetExceeded}
		}
		c.Set("budget_reservations", res)
		return nil
	})
	c.Request = c.Request.WithContext(service.WithOverflowGate(c.Request.Context(), gate))
}

// settlePlanAccount records the served request against the plan account that
// served it (quota windows, KV-cache affinity, last-used stamp). It is a no-op
// for a route without an account, so handlers pass their winning route as is.
func settlePlanAccount(c *gin.Context, route *router.RouteResult, tokens int) {
	service.SettlePlanAccount(c.Request.Context(), route, tokens)
}
