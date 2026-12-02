package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestUXCCatalogMatchesModel(t *testing.T) {
	model := awsmodels.UXCModel()
	if len(uxcOperations) != len(model.Operations) {
		t.Fatalf("catalog %d, model %d", len(uxcOperations), len(model.Operations))
	}
	for _, op := range uxcOperations {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
	}
}

func TestUXCAccountCustomizations(t *testing.T) {
	_, ts := newRjdTestServer(t)
	if _, out := rjdCall(t, ts, "uxc", "GET", "/v1/account-customizations", ""); out["accountColor"] != "none" {
		t.Fatalf("default: %v", out)
	}
	status, out := rjdCall(t, ts, "uxc", "PATCH", "/v1/account-customizations", `{"accountColor":"teal","visibleServices":["ec2","s3","ec2"],"visibleRegions":["us-east-1"]}`)
	if status != http.StatusOK || out["accountColor"] != "teal" || len(out["visibleServices"].([]any)) != 2 {
		t.Fatalf("update: %d %v", status, out)
	}
	// Only the members sent change.
	rjdCall(t, ts, "uxc", "PATCH", "/v1/account-customizations", `{"accountColor":"red"}`)
	if _, out := rjdCall(t, ts, "uxc", "GET", "/v1/account-customizations", ""); out["accountColor"] != "red" || len(out["visibleRegions"].([]any)) != 1 {
		t.Fatalf("patch: %v", out)
	}
	for field, body := range map[string]string{"visibleServices": `{"visibleServices":["notaservice"]}`, "visibleRegions": `{"visibleRegions":["xx-nowhere-9"]}`, "accountColor": `{"accountColor":"plaid"}`} {
		status, out := rjdCall(t, ts, "uxc", "PATCH", "/v1/account-customizations", body)
		msg, _ := out["message"].(string)
		if status != http.StatusBadRequest || out["__code"] != "ValidationException" || !strings.Contains(msg, field) {
			t.Fatalf("%s: %d %v", body, status, out)
		}
	}
}

func TestUXCListServicesPages(t *testing.T) {
	_, ts := newRjdTestServer(t)
	var all []any
	path := "/v1/services?maxResults=10"
	for i := 0; i < 20; i++ {
		_, out := rjdCall(t, ts, "uxc", "GET", path, "")
		all = append(all, out["services"].([]any)...)
		next, _ := out["nextToken"].(string)
		if next == "" {
			break
		}
		if len(next) < 32 {
			t.Fatalf("token too short: %q", next)
		}
		path = "/v1/services?maxResults=10&nextToken=" + next
	}
	if len(all) != len(uxcServices) {
		t.Fatalf("paged %d of %d", len(all), len(uxcServices))
	}
	if status, _ := rjdCall(t, ts, "uxc", "GET", "/v1/services?nextToken="+strings.Repeat("A", 40), ""); status != http.StatusBadRequest {
		t.Fatalf("bad token: %d", status)
	}
	// Requests signed for other services are not UXC's.
	if status, out := rjdCall(t, ts, "s3", "GET", "/v1/account-customizations", ""); status == http.StatusOK && out["accountColor"] != nil {
		t.Fatal("s3-signed request was served as UXC")
	}
}
