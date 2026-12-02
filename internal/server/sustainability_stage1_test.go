package server

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestSustainabilityCatalogMatchesModel(t *testing.T) {
	model := awsmodels.SustainabilityModel()
	if len(sustOperations) != len(model.Operations) {
		t.Fatalf("catalog %d, model %d", len(sustOperations), len(model.Operations))
	}
	for _, op := range sustOperations {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
	}
}

func TestSustainabilityBuckets(t *testing.T) {
	start := time.Date(2025, 2, 15, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b, err := sustBuckets(start, end, "YEARLY_FISCAL", 4)
	if err != nil || len(b) != 2 || !b[0][0].Equal(start) || !b[1][0].Equal(time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("fiscal years: %v %v", b, err)
	}
	if b, _ := sustBuckets(start, end, "QUARTERLY_CALENDAR", 1); len(b) != 4 {
		t.Fatalf("quarters: %v", b)
	}
	if _, err := sustBuckets(time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), end, "MONTHLY", 1); err == nil {
		t.Fatal("too many periods were accepted")
	}
}

func TestSustainabilityFollowsResources(t *testing.T) {
	srv, ts := newRjdTestServer(t)
	now := time.Now().UTC()
	period := `"TimePeriod":{"Start":` + jsonNum(now.Add(-48*time.Hour)) + `,"End":` + jsonNum(now.Add(time.Hour)) + `}`
	_, out := rjdCall(t, ts, "sustainability", "POST", "/v1/estimated-carbon-emissions", `{`+period+`,"GroupBy":["SERVICE"]}`)
	if len(out["Results"].([]any)) != 0 {
		t.Fatalf("nothing running yet: %v", out)
	}
	if _, err := srv.s3.CreateBucket("sust-bucket"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	_, out = rjdCall(t, ts, "sustainability", "POST", "/v1/estimated-carbon-emissions", `{`+period+`,"GroupBy":["SERVICE"],"EmissionsTypes":["TOTAL_LBM_CARBON_EMISSIONS","TOTAL_MBM_CARBON_EMISSIONS"]}`)
	results := out["Results"].([]any)
	if len(results) == 0 {
		t.Fatalf("bucket not counted: %v", out)
	}
	r := results[len(results)-1].(map[string]any)
	values := r["EmissionsValues"].(map[string]any)
	lbm := values["TOTAL_LBM_CARBON_EMISSIONS"].(map[string]any)["Value"].(float64)
	mbm := values["TOTAL_MBM_CARBON_EMISSIONS"].(map[string]any)["Value"].(float64)
	if r["DimensionsValues"].(map[string]any)["SERVICE"] != "AmazonS3" || lbm <= 0 || mbm >= lbm {
		t.Fatalf("result: %v", r)
	}
	_, out = rjdCall(t, ts, "sustainability", "POST", "/v1/estimated-water-allocation-dimension-values", `{`+period+`,"Dimensions":["SERVICE"]}`)
	if res := out["Results"].([]any); len(res) != 1 || res[0].(map[string]any)["Value"] != "AmazonS3" {
		t.Fatalf("dimension values: %v", out)
	}
	_, out = rjdCall(t, ts, "sustainability", "POST", "/v1/estimated-water-allocation", `{`+period+`,"FilterBy":{"Dimensions":{"SERVICE":["AmazonEC2"]}}}`)
	for _, item := range out["Results"].([]any) {
		v := item.(map[string]any)["AllocationValues"].(map[string]any)["TOTAL_WATER_WITHDRAWALS"].(map[string]any)
		if v["Value"].(float64) != 0 || v["Unit"] != "m3" {
			t.Fatalf("filtered out S3: %v", out)
		}
	}
	for _, body := range []string{`{"TimePeriod":{"Start":10,"End":5}}`, `{}`, `{` + period + `,"Granularity":"HOURLY"}`} {
		if status, out := rjdCall(t, ts, "sustainability", "POST", "/v1/estimated-carbon-emissions", body); status != http.StatusBadRequest || out["Message"] == nil {
			t.Fatalf("%s: %d %v", body, status, out)
		}
	}
}

func jsonNum(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
