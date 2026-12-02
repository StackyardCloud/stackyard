package server

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Billing and Cost Management Recommended Actions: awsJson1_0,
// X-Amz-Target AWSBillingAndCostManagementRecommendedActions.*, signed
// bcm-recommended-actions, served through c9Serve (cloud9.go). Actions are
// derived on every call from the other billing stores (Budgets, Cost
// Optimization Hub, Account and Free Tier), each read under
// its own lock in turn, so they appear and clear as that state changes.

const braTargetPrefix = "AWSBillingAndCostManagementRecommendedActions."

var braAPI = &c9JSONAPI{
	prefix: braTargetPrefix, signing: "bcm-recommended-actions", host: "bcm-recommended-actions.",
	contentType: "application/x-amz-json-1.0", invalidCode: "ValidationException", model: awsmodels.BCMRecommendedActionsModel,
}

func init() {
	braAPI.handlers = map[string]c9Handler{"ListRecommendedActions": (*Server).braListRecommendedActions}
}

func (s *Server) handleBCMRecommendedActionsJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.c9Serve(w, r, braAPI, braOperationByName)
}

type braAction struct {
	typ, severity, feature string
	context                map[string]string
	steps                  []string
	updated                time.Time
}

// braBudgetFacts counts the account's budgets and lists those whose actual
// spend is over their limit. It takes the Budgets lock.
func braBudgetFacts(st *budStore, account string) (int, []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	var over []string
	for _, b := range st.budgets {
		if b.account != account {
			continue
		}
		n++
		limit, _ := strconv.ParseFloat(budStr(budMap(b.budget, "BudgetLimit"), "Amount"), 64)
		spent, _ := strconv.ParseFloat(budStr(budMap(budMap(b.budget, "CalculatedSpend"), "ActualSpend"), "Amount"), 64)
		if limit > 0 && spent > limit {
			over = append(over, b.name)
		}
	}
	sort.Strings(over)
	return n, over
}

// braActions derives the caller's recommended actions; each store's lock is
// taken and released in turn.
func (s *Server) braActions(now time.Time) []braAction {
	var out []braAction
	budgets, over := braBudgetFacts(s.budgets, acctCaller)
	if budgets == 0 {
		out = append(out, braAction{typ: "CREATE_BUDGET", severity: "WARNING", feature: "BUDGETS",
			steps: []string{"Open AWS Budgets and create a cost budget for the account."}, updated: now})
	}
	for _, name := range over {
		out = append(out, braAction{typ: "REVIEW_BUDGETS_EXCEEDED", severity: "CRITICAL", feature: "BUDGETS",
			context: map[string]string{"budgetName": name}, steps: []string{"Review spend against budget " + name + "."}, updated: now})
	}

	coh := s.costOptimizationHub
	coh.mu.Lock()
	cohStatus, cohUpdated := coh.status, coh.updated
	coh.mu.Unlock()
	if cohStatus != "Active" {
		out = append(out, braAction{typ: "ENABLE_COST_OPTIMIZATION_HUB", severity: "INFO", feature: "COST_OPTIMIZATION_HUB",
			steps: []string{"Opt in to Cost Optimization Hub to see savings recommendations."}, updated: cohUpdated})
	} else {
		out = append(out, braAction{typ: "REVIEW_SAVINGS_OPPORTUNITY_RECOMMENDATIONS", severity: "INFO", feature: "COST_OPTIMIZATION_HUB",
			steps: []string{"Review the savings opportunities in Cost Optimization Hub."}, updated: cohUpdated})
	}

	acct := s.account
	acct.mu.Lock()
	hasBilling := false
	if a := acct.accounts[acctCaller]; a != nil {
		_, hasBilling = a.contacts["BILLING"]
	}
	acct.mu.Unlock()
	if !hasBilling {
		out = append(out, braAction{typ: "ADD_ALTERNATE_BILLING_CONTACT", severity: "WARNING", feature: "ACCOUNT",
			steps: []string{"Add a billing alternate contact to the account."}, updated: now})
	}

	ft := s.freeTier
	ft.mu.Lock()
	plan, credits, expires := ft.plan, ft.credits(), now.AddDate(0, 6, 0)
	if !ft.started.IsZero() {
		expires = ft.expires()
	}
	ft.mu.Unlock()
	if plan == "FREE" && now.Before(expires) {
		days := int(expires.Sub(now).Hours() / 24)
		out = append(out,
			braAction{typ: "REVIEW_FREETIER_DAYS_REMAINING", severity: "INFO", feature: "FREE_TIER",
				context: map[string]string{"daysRemaining": strconv.Itoa(days)}, steps: []string{"Upgrade to a paid plan before the free plan ends."}, updated: now},
			braAction{typ: "REVIEW_FREETIER_CREDITS_REMAINING", severity: "INFO", feature: "FREE_TIER",
				context: map[string]string{"creditsRemaining": strconv.FormatFloat(credits, 'f', 2, 64), "currency": "USD"},
				steps:   []string{"Review the Free Tier credits left on the account."}, updated: now})
	}
	return out
}

func braID(a braAction) string {
	return fmt.Sprintf("%016x", billHash("bra", acctCaller, a.typ, a.context["budgetName"]))
}

// braKeep applies the request's action filters.
func braKeep(a braAction, filters []any) bool {
	for _, f := range filters {
		fm, _ := f.(map[string]any)
		var got string
		switch c9Str(fm, "key") {
		case "FEATURE":
			got = a.feature
		case "SEVERITY":
			got = a.severity
		case "TYPE":
			got = a.typ
		}
		hit := invcSet(c9Strings(fm, "values"))[got]
		if hit != (c9Str(fm, "matchOption") == "EQUALS") {
			return false
		}
	}
	return true
}

func (s *Server) braListRecommendedActions(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	filters := c9List(c9Map(in, "filter"), "actions")
	if len(filters) > 10 {
		e := c9Errorf(http.StatusBadRequest, "ValidationException", "At most 10 action filters are allowed.")
		e.reason = "other"
		return nil, e
	}
	items := []any{}
	for _, a := range s.braActions(time.Now().UTC()) {
		if !braKeep(a, filters) {
			continue
		}
		ctx := map[string]any{}
		for k, v := range a.context {
			ctx[k] = v
		}
		items = append(items, map[string]any{
			"id": braID(a), "type": a.typ, "accountId": acctCaller, "severity": a.severity, "feature": a.feature,
			"context": ctx, "nextSteps": c9AnyStrings(a.steps), "lastUpdatedTimeStamp": a.updated.Format(time.RFC3339),
		})
	}
	start, end, next, err := c9Page(c9Str(in, "nextToken"), len(items), c9Int(in, "maxResults", 100), "ValidationException")
	if err != nil {
		err.reason = "other"
		return nil, err
	}
	return map[string]any{"recommendedActions": items[start:end], "nextToken": next}, nil
}
