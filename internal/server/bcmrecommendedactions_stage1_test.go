package server

import (
	"net/http"
	"strings"
	"testing"
)

func braTypes(t *testing.T, out map[string]any) string {
	t.Helper()
	var types []string
	for _, a := range out["recommendedActions"].([]any) {
		types = append(types, a.(map[string]any)["type"].(string))
	}
	return strings.Join(types, ",")
}

func TestBCMRecommendedActionsStage1Derived(t *testing.T) {
	srv, ts := newC9TestServer(t)
	got := braTypes(t, c9OK(t, ts, braAPI, "ListRecommendedActions", `{}`))
	for _, want := range []string{"CREATE_BUDGET", "ENABLE_COST_OPTIMIZATION_HUB", "ADD_ALTERNATE_BILLING_CONTACT", "REVIEW_FREETIER_DAYS_REMAINING"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	// Acting on the other services clears the matching actions.
	srv.budgets.mu.Lock()
	srv.budgets.budgets[budKey(acctCaller, "monthly")] = &budBudget{account: acctCaller, name: "monthly", budget: map[string]any{
		"BudgetLimit":     map[string]any{"Amount": "100", "Unit": "USD"},
		"CalculatedSpend": map[string]any{"ActualSpend": map[string]any{"Amount": "150", "Unit": "USD"}},
	}}
	srv.budgets.mu.Unlock()
	srv.costOptimizationHub.mu.Lock()
	srv.costOptimizationHub.status = "Active"
	srv.costOptimizationHub.mu.Unlock()
	got = braTypes(t, c9OK(t, ts, braAPI, "ListRecommendedActions", `{}`))
	if strings.Contains(got, "CREATE_BUDGET") || strings.Contains(got, "ENABLE_COST_OPTIMIZATION_HUB") ||
		!strings.Contains(got, "REVIEW_BUDGETS_EXCEEDED") || !strings.Contains(got, "REVIEW_SAVINGS_OPPORTUNITY_RECOMMENDATIONS") {
		t.Fatalf("after changes: %s", got)
	}
	only := braTypes(t, c9OK(t, ts, braAPI, "ListRecommendedActions", `{"filter":{"actions":[{"key":"FEATURE","matchOption":"EQUALS","values":["BUDGETS"]}]}}`))
	if only != "REVIEW_BUDGETS_EXCEEDED" {
		t.Fatalf("filtered: %s", only)
	}
	page := c9OK(t, ts, braAPI, "ListRecommendedActions", `{"maxResults":1}`)
	if len(page["recommendedActions"].([]any)) != 1 || page["nextToken"] == nil {
		t.Fatalf("page: %v", page)
	}
	if code := c9Fail(t, ts, braAPI, "ListRecommendedActions", `{"nextToken":"oops"}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("bad token: %s", code)
	}
}
