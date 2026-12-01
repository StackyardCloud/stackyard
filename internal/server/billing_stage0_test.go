package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestBillingStage0CatalogsMatchModels(t *testing.T) {
	for _, c := range []struct {
		name  string
		ops   map[string]bool
		model *awsmodels.Model
		api   *c9JSONAPI
	}{
		{"billing", billOperationByName, awsmodels.BillingModel(), billAPI},
		{"pricing", prcOperationByName, awsmodels.PricingModel(), prcAPI},
		{"cur", curOperationByName, awsmodels.CostAndUsageReportServiceModel(), curAPI},
		{"bcm-recommended-actions", braOperationByName, awsmodels.BCMRecommendedActionsModel(), braAPI},
	} {
		if len(c.ops) != len(c.model.Operations) || len(c.api.handlers) != len(c.ops) {
			t.Fatalf("%s: catalog %d, model %d, handlers %d", c.name, len(c.ops), len(c.model.Operations), len(c.api.handlers))
		}
		for op := range c.ops {
			if _, ok := c.model.Operations[op]; !ok || c.api.handlers[op] == nil {
				t.Errorf("%s: %s is not in the model or has no handler", c.name, op)
			}
		}
	}
	model := awsmodels.PricingPlanManagerModel()
	if len(ppmOperations) != len(model.Operations) || len(ppmHandlers) != len(ppmOperations) {
		t.Fatalf("pricing-plan-manager: catalog %d, model %d, handlers %d", len(ppmOperations), len(model.Operations), len(ppmHandlers))
	}
	for _, op := range ppmOperations {
		if _, ok := model.Operations[op.Name]; !ok || ppmHandlers[op.Name] == nil {
			t.Errorf("pricing-plan-manager: %s is not in the model or has no handler", op.Name)
		}
	}
}

// TestBillingStage0NeighboursKeepTraffic sends each billing-family
// neighbour a request signed for it and checks the neighbour answered.
func TestBillingStage0NeighboursKeepTraffic(t *testing.T) {
	_, ts := newC9TestServer(t)
	for _, c := range []struct {
		name, signing, path, target, contentType, body, want string
	}{
		{"budgets", "budgets", "/", "AWSBudgetServiceGateway.DescribeBudgets", "application/x-amz-json-1.1", `{"AccountId":"123456789012"}`, "Budgets"},
		{"billingconductor", "billingconductor", "/list-billing-groups", "", "application/json", `{}`, "BillingGroups"},
		{"bcmdataexports", "bcm-data-exports", "/", "AWSBillingAndCostManagementDataExports.ListExports", "application/x-amz-json-1.1", `{}`, "Exports"},
		{"bcmpricingcalculator", "bcm-pricing-calculator", "/", "AWSBCMPricingCalculator.ListBillScenarios", "application/x-amz-json-1.0", `{}`, "items"},
		{"costoptimizationhub", "cost-optimization-hub", "/", "CostOptimizationHubService.ListEnrollmentStatuses", "application/x-amz-json-1.0", `{}`, "items"},
		{"invoicing", "invoicing", "/", "Invoicing.ListInvoiceUnits", "application/x-amz-json-1.0", `{}`, "InvoiceUnits"},
		{"freetier", "freetier", "/", "AWSFreeTierService.GetAccountPlanState", "application/x-amz-json-1.0", `{}`, "accountPlanType"},
		{"taxsettings", "tax", "/ListTaxRegistrations", "", "application/json", `{}`, "accountDetails"},
		{"awscostmanagement", "ce", "/", "AWSInsightsIndexService.GetAnomalyMonitors", "application/x-amz-json-1.1", `{}`, ""},
	} {
		headers := map[string]string{"Content-Type": c.contentType}
		if c.target != "" {
			headers["X-Amz-Target"] = c.target
		}
		resp := signedRequestWithService(t, http.MethodPost, ts.URL+c.path, []byte(c.body), headers, c.signing)
		body := string(mustBody(t, resp))
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, body)
		}
		for _, mine := range []string{"billingViews", "PriceList", "ReportDefinitions", "recommendedActions", "subscriptionSummaries"} {
			if strings.Contains(body, mine) {
				t.Errorf("%s was answered by a new billing service: %s", c.name, body)
			}
		}
	}

	// The new services' targets signed for a neighbour are left to it.
	for _, c := range []struct {
		api     *c9JSONAPI
		op, key string
	}{
		{billAPI, "ListBillingViews", "billingViews"},
		{prcAPI, "DescribeServices", "Services"},
		{curAPI, "DescribeReportDefinitions", "ReportDefinitions"},
		{braAPI, "ListRecommendedActions", "recommendedActions"},
	} {
		resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
			"Content-Type": c.api.contentType, "X-Amz-Target": c.api.prefix + c.op,
		}, "ce")
		if body := string(mustBody(t, resp)); resp.StatusCode == http.StatusOK && strings.Contains(body, c.key) {
			t.Errorf("ce-signed %s was served by %s: %s", c.op, c.api.signing, body)
		}
		c9OK(t, ts, c.api, c.op, `{}`)
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/v1/ListSubscriptions", []byte(`{}`), map[string]string{"Content-Type": "application/json"}, "ce")
	if body := string(mustBody(t, resp)); strings.Contains(body, "subscriptionSummaries") {
		t.Errorf("ce-signed ListSubscriptions was served by Pricing Plan Manager: %s", body)
	}

	// Bodies of unknown length and unknown members are refused.
	if code := c9Fail(t, ts, billAPI, "ListBillingViews", `{"nope":1}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("unknown member: %s", code)
	}
	if code := c9Fail(t, ts, prcAPI, "DescribeServices", `{"NextToken":"x"}`, http.StatusBadRequest); code != "InvalidNextTokenException" {
		t.Fatalf("bad token: %s", code)
	}
}
