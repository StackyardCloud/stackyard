package server

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Social Messaging keeps its /v1/whatsapp routes next to End User
// Messaging's /v1 routes, and answers unknown routes with a 400.
func TestSocialMessagingStage1RoutesAndErrors(t *testing.T) {
	_, ts := newMessagingTestServer(t)
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+"/v1/whatsapp/waba/list", nil, nil, "social-messaging")
	var out map[string]any
	if err := json.Unmarshal(mustBody(t, resp), &out); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ListLinkedWhatsAppBusinessAccounts: %d %v", resp.StatusCode, err)
	}
	accounts, _ := out["linkedAccounts"].([]any)
	if len(accounts) == 0 {
		t.Fatalf("no linked accounts: %v", out)
	}
	resp = signedRequestWithService(t, http.MethodGet, ts.URL+"/v1/brand-profiles", nil, nil, "social-messaging")
	var errBody map[string]any
	if err := json.Unmarshal(mustBody(t, resp), &errBody); err != nil || resp.StatusCode != http.StatusBadRequest || resp.Header.Get("X-Amzn-ErrorType") != "ValidationException" {
		t.Fatalf("unknown route: %d %v %v", resp.StatusCode, errBody, err)
	}
}
