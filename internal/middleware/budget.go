package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"

	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// budgetScopeDegradeTotal counts requests whose TEAM/ORG budget scope was
// silently dropped because the metadata cache lookup failed (the r61
// finding: during a DB outage teamCache/orgCache miss -> the scope never
// enters `scopes` -> NO reserve AND NO settle for team/org — the request is
// enforced and settled at key scope only; 53/75,391 requests in a 120s
// PG-stop window, team/org counters healed by the hourly DB-based raise but
// the team/org LIMIT was not enforced for that cohort). Fail-open is the
// standing availability posture; this counter + sampled WARN make the
// degradation visible instead of silent.
var budgetScopeDegradeTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "cl_budget_scope_degrade_total",
	Help: "Requests whose team/org budget scope was dropped (metadata lookup failed, typically a DB outage): key-scope-only enforcement/settle until the hourly calibration raise.",
}, []string{"scope", "mode"})

var budgetScopeDegradeLogged atomic.Int64

func noteBudgetScopeDegrade(scope string, id int64) {
	budgetScopeDegradeTotal.WithLabelValues(scope, "rejected_cold").Inc()
	if budgetScopeDegradeLogged.Add(1)%100 == 1 {
		slog.Warn("budget scope DEGRADED: team/org metadata lookup failed (db outage window?) — key-scope-only enforcement/settle for this cohort until the next calibration raise",
			"scope", scope, "id", id)
	}
}

// tokenQuotaMinReservation is the floor of a project token-quota reservation
// when the request body yields no estimate — the same figure the TPM limiter
// falls back to.
const tokenQuotaMinReservation = 2000

// BudgetCheck admits a request against the limits of its key and, when it has
// them, its team, its project and its organization. scopes is published as
// "budget_scopes" for the handler's pre-request reservation, in the order
// they were checked. projectCache may be nil (no project-level enforcement).
// A project with a token quota is published as "token_quota_project"; the
// reservation itself is made by reserveTokenQuota, on the way into
// ReportBudgetUsage.
func BudgetCheck(budgetSvc service.BudgetServiceInterface, teamCache *TeamCache, orgCache *OrgCache, projectCache *ProjectCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		if budgetSvc == nil {
			c.Next()
			return
		}

		apiKey := GetAPIKeyFromContext(c)
		if apiKey == nil {
			c.Next()
			return
		}

		// Collect the budget scopes that have a limit, so the handler can do an
		// atomic pre-request reservation (closing the check-then-act race that the
		// GET-based checks above cannot). Order matters: key → team → project → org.
		scopes := make([]service.BudgetScope, 0, 4)

		if apiKey.MaxBudget > 0 {
			spent, limit, exceeded := budgetSvc.CheckBudget(
				c.Request.Context(), "key",
				fmt.Sprintf("%d", apiKey.ID),
				apiKey.BudgetPeriod, apiKey.MaxBudget,
			)
			if exceeded {
				c.Set("budget_exceeded", true)
				writeGatewayError(c, http.StatusTooManyRequests, "budget_exceeded", fmt.Sprintf("API key budget exceeded: %.4f/%.4f", spent, limit))
				return
			}
			c.Set("key_budget_period", apiKey.BudgetPeriod)
			scopes = append(scopes, service.BudgetScope{
				Scope: "key", ID: fmt.Sprintf("%d", apiKey.ID),
				Period: apiKey.BudgetPeriod, Limit: apiKey.MaxBudget,
			})
		}

		if apiKey.MaxCalls > 0 {
			// Atomic INCR-and-check at admission: the previous GET-based check
			// let N concurrent requests all pass before any of them completed
			// and incremented. Rejected requests are rolled back inside the
			// Lua script. The reservation is refunded post-completion for
			// paths that must not consume the call limit (skip_call_count).
			current, exceeded, pk := budgetSvc.ReserveCall(
				c.Request.Context(), fmt.Sprintf("%d", apiKey.ID),
				apiKey.CallPeriod, apiKey.MaxCalls,
			)
			if exceeded {
				c.Set("call_limit_exceeded", true)
				writeGatewayError(c, http.StatusTooManyRequests, "call_limit_exceeded", fmt.Sprintf("API key call limit exceeded: %d/%d", current, apiKey.MaxCalls))
				return
			}
			c.Set("call_reserved", true)
			c.Set("call_reserved_pk", pk)
		}

		if apiKey.TeamID != nil && *apiKey.TeamID > 0 {
			team, mode := teamCache.GetSafe(c.Request.Context(), *apiKey.TeamID)
			if mode == CacheModeUnavailable {
				// Review 2026-10-21: key-only admission on a metadata miss was an
				// ENFORCEMENT bypass (r61: 53 requests in a DB-outage window).
				// Cold cache + unreachable metadata = fail CLOSED.
				noteBudgetScopeDegrade("team", *apiKey.TeamID)
				c.Set("budget_metadata_unavailable", true)
				writeGatewayError(c, http.StatusServiceUnavailable, "budget_metadata_unavailable", "team budget metadata is temporarily unavailable (cold cache during a database outage); request rejected rather than admitted without the team limit")
				return
			}
			if mode == CacheModeStaleLKG {
				noteBudgetScopeDegradeStale("team", *apiKey.TeamID)
			}
			if team != nil && team.BudgetLimit > 0 {
				spent, limit, exceeded := budgetSvc.CheckBudget(
					c.Request.Context(), "team",
					fmt.Sprintf("%d", team.ID),
					team.BudgetPeriod, team.BudgetLimit,
				)
				if exceeded {
					c.Set("budget_exceeded", true)
					writeGatewayError(c, http.StatusTooManyRequests, "budget_exceeded", fmt.Sprintf("Team budget exceeded: %.4f/%.4f", spent, limit))
					return
				}
				c.Set("team_budget_period", team.BudgetPeriod)
				scopes = append(scopes, service.BudgetScope{
					Scope: "team", ID: fmt.Sprintf("%d", team.ID),
					Period: team.BudgetPeriod, Limit: team.BudgetLimit,
				})
			}
		}

		// Project-level check: the budget of the key's project, when it has one.
		if apiKey.ProjectID != nil && *apiKey.ProjectID > 0 && projectCache != nil {
			project, mode := projectCache.GetSafe(c.Request.Context(), *apiKey.ProjectID)
			if mode == CacheModeUnavailable {
				noteBudgetScopeDegrade("project", *apiKey.ProjectID)
				c.Set("budget_metadata_unavailable", true)
				writeGatewayError(c, http.StatusServiceUnavailable, "budget_metadata_unavailable", "project budget metadata is temporarily unavailable (cold cache during a database outage); request rejected rather than admitted without the project limit")
				return
			}
			if mode == CacheModeStaleLKG {
				noteBudgetScopeDegradeStale("project", *apiKey.ProjectID)
			}
			if project != nil {
				if project.TokenQuotaLimit > 0 {
					c.Set("token_quota_project", project.ID)
					c.Set("token_quota_period", project.TokenQuotaPeriod)
					c.Set("token_quota_limit", project.TokenQuotaLimit)
				}
				if project.BudgetLimit > 0 {
					spent, limit, exceeded := budgetSvc.CheckBudget(
						c.Request.Context(), "project",
						fmt.Sprintf("%d", project.ID),
						project.BudgetPeriod, project.BudgetLimit,
					)
					if exceeded {
						c.Set("budget_exceeded", true)
						writeGatewayError(c, http.StatusTooManyRequests, "budget_exceeded", fmt.Sprintf("Project budget exceeded: %.4f/%.4f", spent, limit))
						return
					}
					c.Set("project_budget_period", project.BudgetPeriod)
					scopes = append(scopes, service.BudgetScope{
						Scope: "project", ID: fmt.Sprintf("%d", project.ID),
						Period: project.BudgetPeriod, Limit: project.BudgetLimit,
					})
				}
			}
		}

		// 3. Org-level check
		if orgCache != nil {
			if orgID := c.GetInt64("org_id"); orgID != 0 {
				org, mode := orgCache.GetSafe(c.Request.Context(), orgID)
				if mode == CacheModeUnavailable {
					noteBudgetScopeDegrade("org", orgID)
					c.Set("budget_metadata_unavailable", true)
					writeGatewayError(c, http.StatusServiceUnavailable, "budget_metadata_unavailable", "organization budget metadata is temporarily unavailable (cold cache during a database outage); request rejected rather than admitted without the organization limit")
					return
				}
				if mode == CacheModeStaleLKG {
					noteBudgetScopeDegradeStale("org", orgID)
				}
				if org != nil && org.BudgetLimit > 0 {
					_, _, exceeded := budgetSvc.CheckBudget(c.Request.Context(), "org", fmt.Sprintf("%d", org.ID), org.BudgetPeriod, org.BudgetLimit)
					if exceeded {
						writeGatewayError(c, http.StatusTooManyRequests, "budget_exceeded", "organization budget exceeded")
						return
					}
					c.Set("org_budget_period", org.BudgetPeriod)
					scopes = append(scopes, service.BudgetScope{
						Scope: "org", ID: fmt.Sprintf("%d", org.ID),
						Period: org.BudgetPeriod, Limit: org.BudgetLimit,
					})
				}
			}
		}

		c.Set("budget_scopes", scopes)
		c.Next()
	}
}

// reserveTokenQuota holds an estimate of the request's tokens against the
// project quota BudgetCheck published ("token_quota_project"). It runs on the
// way into ReportBudgetUsage rather than in BudgetCheck on purpose: the TPM
// limiter sits between the two and refuses a request without ever reaching
// the settle that releases a reservation, so one made in BudgetCheck held its
// estimate for a day (the marker TTL). Endpoints that report no tokens up
// front (video, images, audio, embeddings, batch) are not reserved — the same
// skip the TPM limiter makes; what they do report is counted at settlement,
// and batch tokens arrive through the ledger. Reports false once the request
// has been refused.
func reserveTokenQuota(c *gin.Context, budgetSvc service.BudgetServiceInterface) bool {
	pid, ok := c.Get("token_quota_project")
	if !ok {
		return true
	}
	quota, ok := budgetSvc.(service.TokenQuotaLimiter)
	if !ok || isNonTokenEndpoint(c.Request.URL.Path) {
		return true
	}
	projectID, _ := pid.(int64)
	period, _ := c.Get("token_quota_period")
	periodStr, _ := period.(string)
	limitv, _ := c.Get("token_quota_limit")
	limit, _ := limitv.(int64)
	estimate := estimateTokens(c)
	if estimate <= 0 || estimate < tokenQuotaMinReservation {
		estimate = tokenQuotaMinReservation
	}
	reqID := c.GetString("request_id")
	if reqID == "" {
		reqID = uuid.NewString()
	}
	usage, exceeded, pk, err := quota.ReserveTokens(c.Request.Context(), projectID, periodStr, limit, int64(estimate), reqID)
	if err != nil {
		// Fail open, like the TPM limiter: the quota is a ceiling on
		// spending, not a safety gate.
		slog.Warn("token quota reserve failed; request admitted without a reservation", "project_id", projectID, "error", err)
		return true
	}
	if exceeded {
		c.Set("token_quota_exceeded", true)
		writeGatewayError(c, http.StatusTooManyRequests, "token_quota_exceeded", fmt.Sprintf("Project token quota exceeded: %d/%d", usage, limit))
		return false
	}
	c.Set("token_quota_reserved", estimate)
	c.Set("token_quota_pk", pk)
	c.Set("token_quota_req_id", reqID)
	return true
}

// AdminBudgetCheck checks team and org budget for admin/playground routes.
// It reads team_id/org_id from JWT context instead of api_key.
// Pass nil budgetSvc to disable (Community mode).
//
// Like BudgetCheck it publishes the limited scopes as "budget_scopes" so a
// handler whose cost is only known later (video tasks) can hand them to the
// settlement path; it used to check only, which left Playground video spend
// outside every team budget (audit #13).
func AdminBudgetCheck(budgetSvc service.BudgetServiceInterface, teamCache *TeamCache, orgCache *OrgCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		if budgetSvc == nil {
			c.Next()
			return
		}
		scopes := make([]service.BudgetScope, 0, 2)

		teamIDVal, _ := c.Get("team_id")
		tid, ok := teamIDVal.(int64)
		if ok && tid > 0 {
			team, mode := teamCache.GetSafe(c.Request.Context(), tid)
			if mode == CacheModeUnavailable {
				noteBudgetScopeDegrade("team", tid)
				writeGatewayError(c, http.StatusServiceUnavailable, "budget_metadata_unavailable", "team budget metadata is temporarily unavailable; request rejected")
				return
			}
			if mode == CacheModeStaleLKG {
				noteBudgetScopeDegradeStale("team", tid)
			}
			if team != nil && team.BudgetLimit > 0 {
				spent, limit, exceeded := budgetSvc.CheckBudget(
					c.Request.Context(), "team",
					fmt.Sprintf("%d", team.ID),
					team.BudgetPeriod, team.BudgetLimit,
				)
				if exceeded {
					c.Set("budget_exceeded", true)
					writeGatewayError(c, http.StatusTooManyRequests, "budget_exceeded", fmt.Sprintf("Team budget exceeded: %.4f/%.4f", spent, limit))
					return
				}
				c.Set("team_budget_period", team.BudgetPeriod)
				scopes = append(scopes, service.BudgetScope{
					Scope: "team", ID: fmt.Sprintf("%d", team.ID),
					Period: team.BudgetPeriod, Limit: team.BudgetLimit,
				})
			}
		}

		// Org-level check
		if orgCache != nil {
			if orgID := c.GetInt64("org_id"); orgID != 0 {
				org, mode := orgCache.GetSafe(c.Request.Context(), orgID)
				if mode == CacheModeUnavailable {
					noteBudgetScopeDegrade("org", orgID)
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
						"type": "budget_metadata_unavailable", "message": "organization budget metadata is temporarily unavailable; request rejected",
					}})
					c.Abort()
					return
				}
				if mode == CacheModeStaleLKG {
					noteBudgetScopeDegradeStale("org", orgID)
				}
				if org != nil && org.BudgetLimit > 0 {
					_, _, exceeded := budgetSvc.CheckBudget(c.Request.Context(), "org", fmt.Sprintf("%d", org.ID), org.BudgetPeriod, org.BudgetLimit)
					if exceeded {
						writeGatewayError(c, http.StatusTooManyRequests, "budget_exceeded", "organization budget exceeded")
						return
					}
					c.Set("org_budget_period", org.BudgetPeriod)
					scopes = append(scopes, service.BudgetScope{
						Scope: "org", ID: fmt.Sprintf("%d", org.ID),
						Period: org.BudgetPeriod, Limit: org.BudgetLimit,
					})
				}
			}
		}

		c.Set("budget_scopes", scopes)
		c.Next()
	}
}

// noteBudgetScopeDegradeStale counts enforcement on a last-known-good
// snapshot (DB unreachable, snapshot age <= ttl+staleWindow): the limit is
// STILL enforced and the scope IS reserved/settled — this is the
// availability-preserving branch of the fail-safe, distinct from the
// cold-cache rejection.
func noteBudgetScopeDegradeStale(scope string, id int64) {
	budgetScopeDegradeTotal.WithLabelValues(scope, "stale_lkg").Inc()
}
