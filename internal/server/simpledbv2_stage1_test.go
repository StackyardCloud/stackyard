package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func TestSimpleDBV2CatalogMatchesModel(t *testing.T) {
	model := awsmodels.SimpleDBV2Model()
	if len(sdb2Operations) != len(model.Operations) {
		t.Fatalf("catalog %d, model %d", len(sdb2Operations), len(model.Operations))
	}
	for _, op := range sdb2Operations {
		if _, ok := model.Operations[op.Name]; !ok {
			t.Errorf("%s is not in the model", op.Name)
		}
	}
}

func sdb2WaitStatus(t *testing.T, call func(string) map[string]any, arn, want string) map[string]any {
	t.Helper()
	for i := 0; i < 60; i++ {
		out := call(arn)
		if out["exportStatus"] == want {
			return out
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("export %s never reached %s", arn, want)
	return nil
}

func TestSimpleDBV2ExportToS3(t *testing.T) {
	srv, ts := newRjdTestServer(t)
	if _, err := srv.s3.CreateBucket("sdb-exports"); err != nil {
		t.Fatal(err)
	}
	get := func(arn string) map[string]any {
		_, out := rjdCall(t, ts, "sdb", "POST", "/v2/GetExport", `{"exportArn":"`+arn+`"}`)
		return out
	}
	status, out := rjdCall(t, ts, "sdb", "POST", "/v2/StartDomainExport", `{"domainName":"orders","s3Bucket":"sdb-exports","s3KeyPrefix":"backups","clientToken":"tok-1"}`)
	arn, _ := out["exportArn"].(string)
	if status != http.StatusOK || !strings.HasPrefix(arn, "arn:aws:sdb:us-east-1:123456789012:domain/orders/export/") {
		t.Fatalf("start: %d %v", status, out)
	}
	if first := get(arn); first["exportStatus"] != "PENDING" {
		t.Fatalf("new export: %v", first)
	}
	done := sdb2WaitStatus(t, get, arn, "SUCCEEDED")
	manifest, _ := done["exportManifest"].(string)
	obj, err := srv.s3.GetObject("sdb-exports", manifest)
	if err != nil || !strings.HasPrefix(manifest, "backups/AWSSimpleDB/") || !strings.Contains(string(obj.Body), `"domainName":"orders"`) {
		t.Fatalf("manifest %q: %v %s", manifest, err, obj.Body)
	}
	// The same token is idempotent; reused with other parameters it conflicts.
	if _, again := rjdCall(t, ts, "sdb", "POST", "/v2/StartDomainExport", `{"domainName":"orders","s3Bucket":"sdb-exports","s3KeyPrefix":"backups","clientToken":"tok-1"}`); again["exportArn"] != arn {
		t.Fatalf("retry: %v", again)
	}
	if status, out := rjdCall(t, ts, "sdb", "POST", "/v2/StartDomainExport", `{"domainName":"other","s3Bucket":"sdb-exports","clientToken":"tok-1"}`); status != http.StatusBadRequest || out["__code"] != "ConflictException" {
		t.Fatalf("token reuse: %d %v", status, out)
	}
	// A missing bucket fails the export.
	_, out = rjdCall(t, ts, "sdb", "POST", "/v2/StartDomainExport", `{"domainName":"orders","s3Bucket":"no-such-bucket"}`)
	failed := sdb2WaitStatus(t, get, out["exportArn"].(string), "FAILED")
	if failed["failureCode"] != "S3BucketNotFound" {
		t.Fatalf("failed export: %v", failed)
	}
	_, list := rjdCall(t, ts, "sdb", "POST", "/v2/ListExports", `{"domainName":"orders","maxResults":1}`)
	if len(list["exportSummaries"].([]any)) != 1 || list["nextToken"] != "1" {
		t.Fatalf("list page: %v", list)
	}
	for body, code := range map[string]string{
		`{"domainName":"x","s3Bucket":"sdb-exports"}`:                              "InvalidParameterValueException",
		`{"domainName":"orders","s3Bucket":"sdb-exports","s3SseKmsKeyId":"key-1"}`: "InvalidParameterCombinationException",
	} {
		if status, out := rjdCall(t, ts, "sdb", "POST", "/v2/StartDomainExport", body); status != http.StatusBadRequest || out["__code"] != code {
			t.Fatalf("%s: %d %v", body, status, out)
		}
	}
	if status, out := rjdCall(t, ts, "sdb", "POST", "/v2/GetExport", `{"exportArn":"arn:aws:sdb:us-east-1:123456789012:domain/x/export/none"}`); status != http.StatusBadRequest || out["__code"] != "NoSuchExportException" {
		t.Fatalf("missing export: %d %v", status, out)
	}
	if status, out := rjdCall(t, ts, "sdb", "POST", "/v2/ListExports", `{"nextToken":"999"}`); status != http.StatusBadRequest || out["__code"] != "InvalidNextTokenException" {
		t.Fatalf("bad token: %d %v", status, out)
	}
}

func TestSimpleDBV2ClaimsOnlyV2Paths(t *testing.T) {
	_, ts := newRjdTestServer(t)
	// sdb-signed requests outside /v2/ (the SimpleDB v1 query API) are left alone.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte("Action=ListDomains&Version=2009-04-15"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "sdb")
	if body := string(mustBody(t, resp)); strings.Contains(body, "UnknownOperationException") && strings.Contains(body, `"message"`) {
		t.Fatalf("v1 request was claimed by SimpleDB v2: %s", body)
	}
	if status, _ := rjdCall(t, ts, "s3", "POST", "/v2/ListExports", `{}`); status == http.StatusOK {
		t.Fatal("s3-signed request was served as SimpleDB v2")
	}
}
