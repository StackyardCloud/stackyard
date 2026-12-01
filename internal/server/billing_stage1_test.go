package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func billStatus(t *testing.T, out map[string]any) string {
	t.Helper()
	view, _ := out["billingView"].(map[string]any)
	health, _ := view["healthStatus"].(map[string]any)
	code, _ := health["statusCode"].(string)
	return code
}

func TestBillingStage1Views(t *testing.T) {
	srv, ts := newC9TestServer(t)
	primary := billViewARN("primary")
	create := func(name string, sources ...string) string {
		raw, _ := json.Marshal(map[string]any{"name": name, "sourceViews": sources,
			"dataFilterExpression": map[string]any{"dimensions": map[string]any{"key": "LINKED_ACCOUNT", "values": []string{"123456789012"}}}})
		arn, _ := c9OK(t, ts, billAPI, "CreateBillingView", string(raw))["arn"].(string)
		return arn
	}
	a := create("team-a", primary)
	get := func(arn string) map[string]any { return c9OK(t, ts, billAPI, "GetBillingView", `{"arn":"`+arn+`"}`) }
	if s := billStatus(t, get(a)); s != "CREATING" {
		t.Fatalf("new view: %s", s)
	}
	// Age the view past its creation window.
	srv.billing.mu.Lock()
	srv.billing.views[a].pendingUntil = time.Now().Add(-time.Second)
	srv.billing.mu.Unlock()
	if s := billStatus(t, get(a)); s != "HEALTHY" {
		t.Fatalf("settled view: %s", s)
	}
	b := create("team-b", a)

	for _, c := range []struct {
		op, body string
		status   int
		code     string
	}{
		{"CreateBillingView", `{"name":"bad","sourceViews":["` + billViewARN("missing") + `"]}`, http.StatusNotFound, "ResourceNotFoundException"},
		{"CreateBillingView", `{"name":"bad","sourceViews":["` + primary + `"],"dataFilterExpression":{"dimensions":{"key":"LINKED_ACCOUNT","values":["abc"]}}}`, http.StatusBadRequest, "ValidationException"},
		{"AssociateSourceViews", `{"arn":"` + a + `","sourceViews":["` + b + `"]}`, http.StatusBadRequest, "ValidationException"},
		{"UpdateBillingView", `{"arn":"` + primary + `","name":"x"}`, http.StatusBadRequest, "ValidationException"},
		{"DisassociateSourceViews", `{"arn":"` + b + `","sourceViews":["` + a + `"]}`, http.StatusBadRequest, "ValidationException"},
		{"TagResource", `{"resourceArn":"` + a + `","resourceTags":[{"key":"aws:x","value":"1"}]}`, http.StatusBadRequest, "ValidationException"},
	} {
		if code := c9Fail(t, ts, billAPI, c.op, c.body, c.status); code != c.code {
			t.Fatalf("%s %s: %s", c.op, c.body, code)
		}
	}
	if code := c9Fail(t, ts, billAPI, "DeleteBillingView", `{"arn":"`+a+`"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("delete source: %s", code)
	}
	if got := get(a)["billingView"].(map[string]any); got["derivedViewCount"] != float64(1) {
		t.Fatalf("derived count: %v", got)
	}
	c9OK(t, ts, billAPI, "DeleteBillingView", `{"arn":"`+a+`","force":true}`)
	got := get(b)["billingView"].(map[string]any)["healthStatus"].(map[string]any)
	if got["statusCode"] != "UNHEALTHY" || !strings.Contains(strings.Join(c9Strings(got, "statusReasons"), ","), "SOURCE_VIEW_NOT_FOUND") {
		t.Fatalf("orphaned view: %v", got)
	}
	if code := c9Fail(t, ts, billAPI, "CreateBillingView", `{"name":"c","sourceViews":["`+b+`"]}`, http.StatusBadRequest); code != "BillingViewHealthStatusException" {
		t.Fatalf("unhealthy source: %s", code)
	}

	c9OK(t, ts, billAPI, "TagResource", `{"resourceArn":"`+b+`","resourceTags":[{"key":"team","value":"b"}]}`)
	tags := c9OK(t, ts, billAPI, "ListTagsForResource", `{"resourceArn":"`+b+`"}`)["resourceTags"].([]any)
	if len(tags) != 1 {
		t.Fatalf("tags: %v", tags)
	}
	list := c9OK(t, ts, billAPI, "ListBillingViews", `{"billingViewTypes":["CUSTOM"],"names":[{"searchOption":"STARTS_WITH","searchValue":"team"}]}`)
	if views := list["billingViews"].([]any); len(views) != 1 {
		t.Fatalf("list: %v", views)
	}
	segs := c9OK(t, ts, billAPI, "ListBillingViewSegments", `{"arn":"`+primary+`"}`)["items"].([]any)
	if len(segs) != 1 || segs[0].(map[string]any)["domain"] != "BILLABLE" {
		t.Fatalf("segments: %v", segs)
	}
	policy := c9OK(t, ts, billAPI, "GetResourcePolicy", `{"resourceArn":"`+primary+`"}`)["policy"].(string)
	if !strings.Contains(policy, "billing:GetBillingView") {
		t.Fatalf("policy: %s", policy)
	}
}

func TestBillingStage1Credits(t *testing.T) {
	_, ts := newC9TestServer(t)
	credits := func() map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, c := range c9OK(t, ts, billAPI, "GetCredits", `{"accountId":"123456789012","startDate":0}`)["credits"].([]any) {
			cm := c.(map[string]any)
			out[cm["description"].(string)] = cm
		}
		return out
	}
	seeded := credits()["AWS Activate credits"]
	// Six closed months at 5% of 500.00 leave 350.00.
	if got := seeded["remainingAmount"].(map[string]any)["currencyAmount"]; got != "350.00" {
		t.Fatalf("remaining: %v", got)
	}
	hist := c9OK(t, ts, billAPI, "GetCreditAllocationHistory", `{"accountId":"123456789012","creditId":`+seeded["creditId"].(string)+`,"startDate":0,"endDate":4102444800}`)
	if n := len(hist["creditAllocationHistoryList"].([]any)); n != 7 {
		t.Fatalf("allocation months: %d", n)
	}

	c9OK(t, ts, billAPI, "RedeemCredits", `{"promoCode":"SPRING-2026"}`)
	if code := c9Fail(t, ts, billAPI, "RedeemCredits", `{"promoCode":"SPRING-2026"}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("redeem twice: %s", code)
	}
	promo := credits()["Promo code SPRING-2026"]
	id, amount := promo["creditId"].(string), promo["remainingAmount"].(map[string]any)["currencyAmount"].(string)
	if code := c9Fail(t, ts, billAPI, "SplitCredit", `{"creditId":"`+id+`","portions":[{"amount":"1.00"},{"amount":"1.00"}]}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("split mismatch: %s", code)
	}
	cents, _ := billParseMoney(amount)
	half := billMoney(cents / 2)
	rest := billMoney(cents - cents/2)
	dry := c9OK(t, ts, billAPI, "SplitCredit", `{"creditId":"`+id+`","dryRun":true,"portions":[{"amount":"`+half+`"},{"amount":"`+rest+`"}]}`)
	if dry["dryRun"] != true || credits()["Promo code SPRING-2026"] == nil {
		t.Fatalf("dry run changed state: %v", dry)
	}
	split := c9OK(t, ts, billAPI, "SplitCredit", `{"creditId":"`+id+`","clientToken":"tok-1","portions":[{"amount":"`+half+`","description":"half a"},{"amount":"`+rest+`","description":"half b"}]}`)
	again := c9OK(t, ts, billAPI, "SplitCredit", `{"creditId":"`+id+`","clientToken":"tok-1","portions":[{"amount":"`+half+`"},{"amount":"`+rest+`"}]}`)
	if len(split["childCredits"].([]any)) != 2 || again["parentCreditId"] != id {
		t.Fatalf("split: %v / %v", split, again)
	}
	child := split["childCredits"].([]any)[0].(map[string]any)["creditId"].(string)
	if code := c9Fail(t, ts, billAPI, "TransferCredit", `{"creditId":"`+child+`","destinationAccountId":"999999999999"}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("transfer outside org: %s", code)
	}
	moved := c9OK(t, ts, billAPI, "TransferCredit", `{"creditId":"`+child+`","destinationAccountId":"210987654321"}`)
	if moved["amount"] != half {
		t.Fatalf("transfer: %v", moved)
	}
	if code := c9Fail(t, ts, billAPI, "TransferCredit", `{"creditId":"`+child+`","destinationAccountId":"210987654321"}`, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("transfer twice: %s", code)
	}

	// Disabling credit sharing for an account shows in its credits and history.
	c9OK(t, ts, billAPI, "UpdateBillingPreferences", `{"feature":"CREDIT_SHARING","billingPreferencesPerKey":[{"key":"123456789012","value":"DISABLED"}]}`)
	if got := credits()["AWS Activate credits"]; got["creditSharingType"] != "DISABLED" {
		t.Fatalf("sharing: %v", got)
	}
	h := c9OK(t, ts, billAPI, "GetBillingPreferences", `{"features":["CREDIT_SHARING_HISTORY"]}`)["billingPreferences"].([]any)
	if len(h) != 1 || h[0].(map[string]any)["value"] != "DISABLED" {
		t.Fatalf("history: %v", h)
	}
	if code := c9Fail(t, ts, billAPI, "UpdateBillingPreferences", `{"feature":"RI_SHARING_HISTORY","billingPreferencesPerKey":[{"key":"1","value":"ENABLED"}]}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("history update: %s", code)
	}
}

func TestBillingStage1Contracts(t *testing.T) {
	srv, ts := newC9TestServer(t)
	arn := billContractARN("ppa-0001")
	att := `{"contractArn":"` + arn + `","investmentSummaryId":"ppa1-modernize","investmentId":"ppa1-o1","contractDocumentId":"ppa-0001-doc",` +
		`"approverDetails":{"name":"Ana","title":"CFO","email":"ana@example.com"},` +
		`"attestationDetails":{"attestationValue":{"attestationAmount":{"currencyCode":"USD","currencyAmount":"%s"}}}}`
	if code := c9Fail(t, ts, billAPI, "CreateContractualInvestmentAttestation", strings.Replace(att, "%s", "10.00", 1), http.StatusConflict); code != "ConflictException" {
		t.Fatalf("unassociated contract: %s", code)
	}
	if code := c9Fail(t, ts, billAPI, "AssociateContract", `{"contractArn":"`+arn+`","contractDocumentId":"wrong"}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("wrong document: %s", code)
	}
	c9OK(t, ts, billAPI, "AssociateContract", `{"contractArn":"`+arn+`","contractDocumentId":"ppa-0001-doc"}`)
	if code := c9Fail(t, ts, billAPI, "CreateContractualInvestmentAttestation", strings.Replace(att, "%s", "999999.00", 1), http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("over the ceiling: %s", code)
	}
	id := c9OK(t, ts, billAPI, "CreateContractualInvestmentAttestation", strings.Replace(att, "%s", "10.00", 1))["attestationId"].(string)
	c9OK(t, ts, billAPI, "CancelContractualInvestmentAttestation", `{"contractArn":"`+arn+`","attestationId":"`+id+`","reason":"typo"}`)
	if code := c9Fail(t, ts, billAPI, "CancelContractualInvestmentAttestation", `{"contractArn":"`+arn+`","attestationId":"`+id+`","reason":"again"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("cancel twice: %s", code)
	}
	srv.billing.mu.Lock()
	srv.billing.attests[id].cancelAt = time.Now().Add(-time.Second)
	srv.billing.mu.Unlock()
	items := c9OK(t, ts, billAPI, "ListContractualInvestmentAttestations", `{"contractArn":"`+arn+`"}`)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["attestationStatus"] != "CANCELLED" {
		t.Fatalf("attestations: %v", items)
	}
	blocked := strings.Replace(strings.ReplaceAll(strings.Replace(att, "%s", "1.00", 1), "ppa-0001", "ppa-0002"), "ppa1-", "ppa2-", -1)
	c9OK(t, ts, billAPI, "AssociateContract", `{"contractArn":"`+billContractARN("ppa-0002")+`","contractDocumentId":"ppa-0002-doc"}`)
	if code := c9Fail(t, ts, billAPI, "CreateContractualInvestmentAttestation", blocked, http.StatusForbidden); code != "AccessDeniedException" {
		t.Fatalf("self-service blocked: %s", code)
	}
	contracts := c9OK(t, ts, billAPI, "ListContracts", `{}`)["items"].([]any)
	if len(contracts) != 2 || contracts[0].(map[string]any)["associationStatus"] != "ASSOCIATED" {
		t.Fatalf("contracts: %v", contracts)
	}
	c9OK(t, ts, billAPI, "DisassociateContract", `{"contractArn":"`+arn+`"}`)
	if code := c9Fail(t, ts, billAPI, "DisassociateContract", `{"contractArn":"`+arn+`"}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("disassociate twice: %s", code)
	}
}

func TestBillingStage1SupportCharges(t *testing.T) {
	_, ts := newC9TestServer(t)
	month := time.Now().UTC().AddDate(0, -1, 0).Format("2006-01")
	sum := c9OK(t, ts, billAPI, "GetEnterpriseSupportChargeSummary", `{"billingMonth":"`+month+`"}`)
	spend, _ := billParseMoney(sum["totalSupportEligibleSpend"].(string))
	charge, _ := billCharge(spend, billEnterpriseTiers)
	if sum["supportCharge"] != billMoney(max(charge, billEnterpriseMinimum)) || sum["isEstimated"] != false {
		t.Fatalf("summary: %v", sum)
	}
	linked := c9OK(t, ts, billAPI, "ListEnterpriseSupportLinkedAccountCharges", `{"billingMonth":"`+month+`"}`)["linkedAccount"].([]any)
	var total int64
	for _, l := range linked {
		c, _ := billParseMoney(l.(map[string]any)["proratedTotalSupportEligibleSpend"].(string))
		total += c
	}
	if total != spend {
		t.Fatalf("linked accounts add up to %d, summary says %d", total, spend)
	}
	biz := c9OK(t, ts, billAPI, "ListBusinessSupportAccountCharges", `{"billingMonth":"`+month+`","accountId":"210987654321"}`)
	if biz["accountCount"] != float64(1) {
		t.Fatalf("business: %v", biz)
	}
	future := time.Now().UTC().AddDate(0, 2, 0).Format("2006-01")
	if code := c9Fail(t, ts, billAPI, "GetEnterpriseSupportChargeSummary", `{"billingMonth":"`+future+`"}`, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("future month: %s", code)
	}
	hist := c9OK(t, ts, billAPI, "ListBusinessSupportSubscriptionHistory", `{"accountId":"123456789012","billingMonth":"2024-03"}`)["subscriptionContracts"].([]any)
	if len(hist) != 1 {
		t.Fatalf("history: %v", hist)
	}
}
