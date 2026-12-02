package server

import (
	"net/http"
	"strings"
	"testing"
)

func curDef(name, bucket, extra string) string {
	return `{"ReportName":"` + name + `","TimeUnit":"DAILY","Format":"textORcsv","Compression":"GZIP","AdditionalSchemaElements":["RESOURCES"],` +
		`"S3Bucket":"` + bucket + `","S3Prefix":"cur","S3Region":"us-east-1"` + extra + `}`
}

func TestCostAndUsageReportServiceStage1Reports(t *testing.T) {
	srv, ts := newC9TestServer(t)
	if code := c9Fail(t, ts, curAPI, "PutReportDefinition", `{"ReportDefinition":`+curDef("daily", "cur-bucket", "")+`}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("missing bucket: %s", code)
	}
	if _, err := srv.s3.CreateBucket("cur-bucket"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		curDef("x", "cur-bucket", `,"Format":"Parquet"`),
		curDef("x", "cur-bucket", `,"AdditionalArtifacts":["ATHENA"]`),
		curDef("x", "cur-bucket", `,"BillingViewArn":"arn:aws:billing::123456789012:billingview/missing"`),
	} {
		if code := c9Fail(t, ts, curAPI, "PutReportDefinition", `{"ReportDefinition":`+bad+`}`, http.StatusBadRequest); code != "ValidationException" {
			t.Fatalf("%s: %s", bad, code)
		}
	}
	c9OK(t, ts, curAPI, "PutReportDefinition", `{"ReportDefinition":`+curDef("daily", "cur-bucket", `,"BillingViewArn":"`+billViewARN("primary")+`"`)+`,"Tags":[{"Key":"team","Value":"fin"}]}`)
	if code := c9Fail(t, ts, curAPI, "PutReportDefinition", `{"ReportDefinition":`+curDef("daily", "cur-bucket", "")+`}`, http.StatusBadRequest); code != "DuplicateReportNameException" {
		t.Fatalf("duplicate: %s", code)
	}
	if code := c9Fail(t, ts, curAPI, "ModifyReportDefinition", `{"ReportName":"daily","ReportDefinition":`+curDef("renamed", "cur-bucket", "")+`}`, http.StatusBadRequest); code != "ValidationException" {
		t.Fatalf("rename: %s", code)
	}
	c9OK(t, ts, curAPI, "ModifyReportDefinition", `{"ReportName":"daily","ReportDefinition":`+curDef("daily", "cur-bucket", `,"TimeUnit":"HOURLY"`)+`}`)
	defs := c9OK(t, ts, curAPI, "DescribeReportDefinitions", `{}`)["ReportDefinitions"].([]any)
	got := defs[0].(map[string]any)
	if got["TimeUnit"] != "HOURLY" || got["ReportStatus"].(map[string]any)["lastStatus"] != "SUCCESS" {
		t.Fatalf("describe: %v", got)
	}
	if err := srv.s3.DeleteBucket("cur-bucket"); err != nil {
		t.Fatal(err)
	}
	got = c9OK(t, ts, curAPI, "DescribeReportDefinitions", `{}`)["ReportDefinitions"].([]any)[0].(map[string]any)
	if got["ReportStatus"].(map[string]any)["lastStatus"] != "ERROR_NO_BUCKET" {
		t.Fatalf("bucket gone: %v", got)
	}
	c9OK(t, ts, curAPI, "UntagResource", `{"ReportName":"daily","TagKeys":["team"]}`)
	c9OK(t, ts, curAPI, "TagResource", `{"ReportName":"daily","Tags":[{"Key":"env","Value":"prod"}]}`)
	tags := c9OK(t, ts, curAPI, "ListTagsForResource", `{"ReportName":"daily"}`)["Tags"].([]any)
	if len(tags) != 1 || !strings.Contains(tags[0].(map[string]any)["Key"].(string), "env") {
		t.Fatalf("tags: %v", tags)
	}
	msg := c9OK(t, ts, curAPI, "DeleteReportDefinition", `{"ReportName":"daily"}`)["ResponseMessage"].(string)
	if !strings.Contains(msg, "daily") {
		t.Fatalf("delete: %s", msg)
	}
	if code := c9Fail(t, ts, curAPI, "ListTagsForResource", `{"ReportName":"daily"}`, http.StatusBadRequest); code != "ResourceNotFoundException" {
		t.Fatalf("tags of deleted: %s", code)
	}
}
