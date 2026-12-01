package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ppmCall sends a signed REST request and returns status, ETag and body.
func ppmCall(t *testing.T, ts *httptest.Server, op, ifMatch, body string) (int, string, map[string]any) {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/json"}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/v1/"+op, []byte(body), headers, "pricingplanmanager")
	raw := mustBody(t, resp)
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: decode %q: %v", op, raw, err)
	}
	if resp.StatusCode != http.StatusOK {
		out["code"] = resp.Header.Get("X-Amzn-ErrorType")
	}
	return resp.StatusCode, resp.Header.Get("ETag"), out
}

func ppmOK(t *testing.T, ts *httptest.Server, op, ifMatch, body string) (string, map[string]any) {
	t.Helper()
	status, etag, out := ppmCall(t, ts, op, ifMatch, body)
	if status != http.StatusOK {
		t.Fatalf("%s: %d %v", op, status, out)
	}
	return etag, out
}

func ppmFail(t *testing.T, ts *httptest.Server, op, ifMatch, body string, want int) string {
	t.Helper()
	status, _, out := ppmCall(t, ts, op, ifMatch, body)
	if status != want {
		t.Fatalf("%s: want %d, got %d %v", op, want, status, out)
	}
	code, _ := out["code"].(string)
	return code
}

func ppmSettle(srv *Server) {
	srv.pricingPlanManager.mu.Lock()
	defer srv.pricingPlanManager.mu.Unlock()
	for _, p := range srv.pricingPlanManager.subs {
		p.syncUntil = time.Now().Add(-time.Second)
	}
}

func TestPricingPlanManagerStage1Subscriptions(t *testing.T) {
	srv, ts := newC9TestServer(t)
	d1, d2 := "arn:aws:cloudfront::123456789012:distribution/E1", "arn:aws:cloudfront::123456789012:distribution/E2"
	etag, sub := ppmOK(t, ts, "CreateSubscription", "", `{"planFamily":"CloudFront","planTier":"BUSINESS","approvalMode":"MANUAL","resourceArns":["`+d1+`"]}`)
	arn := sub["arn"].(string)
	if sub["status"] != "PENDING_APPROVAL" || etag == "" {
		t.Fatalf("manual paid plan: %v %q", sub, etag)
	}
	for _, c := range []struct{ body, code string }{
		{`{"planFamily":"Lambda","planTier":"PRO","resourceArns":["` + d2 + `"]}`, "ValidationException"},
		{`{"planFamily":"CloudFront","planTier":"GOLD","resourceArns":["` + d2 + `"]}`, "ValidationException"},
		{`{"planFamily":"CloudFront","planTier":"PRO","resourceArns":["arn:aws:s3:::bucket"]}`, "ValidationException"},
	} {
		if code := ppmFail(t, ts, "CreateSubscription", "", c.body, http.StatusBadRequest); code != c.code {
			t.Fatalf("%s: %s", c.body, code)
		}
	}
	if code := ppmFail(t, ts, "CreateSubscription", "", `{"planFamily":"CloudFront","planTier":"PRO","resourceArns":["`+d1+`"]}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("resource taken: %s", code)
	}
	if code := ppmFail(t, ts, "ApprovePaidSubscription", `"stale"`, `{"arn":"`+arn+`"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("stale etag: %s", code)
	}
	if code := ppmFail(t, ts, "ApprovePaidSubscription", "", `{"arn":"`+arn+`"}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("missing If-Match: %s", code)
	}
	etag, sub = ppmOK(t, ts, "ApprovePaidSubscription", etag, `{"arn":"`+arn+`"}`)
	if sub["status"] != "SYNC_IN_PROGRESS" {
		t.Fatalf("approved: %v", sub)
	}
	if code := ppmFail(t, ts, "UpdateSubscription", etag, `{"arn":"`+arn+`","planTier":"PRO"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("update while syncing: %s", code)
	}
	ppmSettle(srv)
	// Downgrades wait for next month; upgrades apply now.
	etag, sub = ppmOK(t, ts, "UpdateSubscription", etag, `{"arn":"`+arn+`","planTier":"PRO"}`)
	if sub["planTier"] != "BUSINESS" || sub["scheduledChange"].(map[string]any)["changeType"] != "DOWNGRADE" {
		t.Fatalf("downgrade: %v", sub)
	}
	etag, sub = ppmOK(t, ts, "CancelSubscriptionChange", etag, `{"arn":"`+arn+`"}`)
	if sub["scheduledChange"] != nil {
		t.Fatalf("change kept: %v", sub)
	}
	if code := ppmFail(t, ts, "CancelSubscriptionChange", etag, `{"arn":"`+arn+`"}`, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("no change: %s", code)
	}
	etag, sub = ppmOK(t, ts, "UpdateSubscription", etag, `{"arn":"`+arn+`","planTier":"PREMIUM"}`)
	if sub["planTier"] != "PREMIUM" || sub["status"] != "SYNC_IN_PROGRESS" {
		t.Fatalf("upgrade: %v", sub)
	}
	etag, sub = ppmOK(t, ts, "AssociateResourcesToSubscription", etag, `{"arn":"`+arn+`","resourceArns":["`+d2+`"]}`)
	if len(sub["resourceArns"].([]any)) != 2 {
		t.Fatalf("associate: %v", sub)
	}
	etag, _ = ppmOK(t, ts, "DisassociateResourcesFromSubscription", etag, `{"arn":"`+arn+`","resourceArns":["`+d1+`"]}`)
	if code := ppmFail(t, ts, "DisassociateResourcesFromSubscription", etag, `{"arn":"`+arn+`","resourceArns":["`+d2+`"]}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("last resource: %s", code)
	}
	_, sub = ppmOK(t, ts, "CancelSubscription", etag, `{"arn":"`+arn+`"}`)
	if sub["scheduledChange"].(map[string]any)["changeType"] != "CANCELLATION" {
		t.Fatalf("cancel: %v", sub)
	}
	// Once the cancellation date passes the subscription is gone.
	srv.pricingPlanManager.mu.Lock()
	srv.pricingPlanManager.subs[arn].change.effective = time.Now().Add(-time.Second)
	srv.pricingPlanManager.mu.Unlock()
	if code := ppmFail(t, ts, "GetSubscription", "", `{"arn":"`+arn+`"}`, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("cancelled: %s", code)
	}
	_, _, list := ppmCall(t, ts, "ListSubscriptions", "", `{}`)
	if n := len(list["subscriptionSummaries"].([]any)); n != 0 {
		t.Fatalf("list: %d", n)
	}
}
