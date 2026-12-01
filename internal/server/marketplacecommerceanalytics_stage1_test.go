package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func mpcaOpNames() []string {
	var out []string
	for _, op := range mpcaOperations {
		out = append(out, op.Name)
	}
	return out
}

func TestMarketplaceCommerceAnalyticsStage1Delivery(t *testing.T) {
	srv, ts := newPcbenTestServer(t)
	if _, err := srv.s3.CreateBucket("mpca-reports"); err != nil {
		t.Fatal(err)
	}
	topic, err := srv.sns.CreateTopic("mpca-notes", nil)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02")
	body := func(bucket, topicArn, date string) string {
		raw, _ := json.Marshal(map[string]any{"dataSetType": "monthly_revenue_billing_and_revenue_data",
			"dataSetPublicationDate": date + "T00:00:00Z", "roleNameArn": "arn:aws:iam::123456789012:role/mca",
			"destinationS3BucketName": bucket, "destinationS3Prefix": "/sales/", "snsTopicArn": topicArn,
			"customerDefinedValues": map[string]string{"run": "1"}})
		return string(raw)
	}
	out := pcbenOK(t, ts, mpcaAPI, "GenerateDataSet", body("mpca-reports", topic.ARN, day))
	if id, _ := out["dataSetRequestId"].(string); len(id) != 36 {
		t.Fatalf("request id: %v", out)
	}
	key := "sales/monthly_revenue_billing_and_revenue_data_" + day + ".csv"
	obj, err := srv.s3.GetObject("mpca-reports", key)
	if err != nil || !strings.HasPrefix(string(obj.Body), "Customer AWS Account Number,Product Title") {
		t.Fatalf("data set %s: %v %q", key, err, obj.Body)
	}
	meta, err := srv.s3.GetObject("mpca-reports", key+".meta.json")
	if err != nil || !strings.Contains(string(meta.Body), `"rowCount":0`) {
		t.Fatalf("metadata: %v %q", err, meta.Body)
	}

	// Support exports land the same way.
	raw := strings.Replace(body("mpca-reports", topic.ARN, day), `"dataSetType":"monthly_revenue_billing_and_revenue_data"`, `"dataSetType":"test_customer_support_contacts_data"`, 1)
	raw = strings.Replace(raw, "dataSetPublicationDate", "fromDate", 1)
	pcbenOK(t, ts, mpcaAPI, "StartSupportDataExport", raw)
	if _, err := srv.s3.GetObject("mpca-reports", "sales/test_customer_support_contacts_data_"+day+".csv"); err != nil {
		t.Fatalf("support export: %v", err)
	}

	// A bucket policy that denies the service principal blocks the write; the
	// call still succeeds (the failure goes to SNS) and nothing is written.
	if _, err := srv.s3.CreateBucket("mpca-locked"); err != nil {
		t.Fatal(err)
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"Service":"marketplacecommerceanalytics.amazonaws.com"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::mpca-locked/*"}]}`
	if err := srv.s3.SetBucketPolicy("mpca-locked", policy); err != nil {
		t.Fatal(err)
	}
	pcbenOK(t, ts, mpcaAPI, "GenerateDataSet", body("mpca-locked", topic.ARN, day))
	if objs, _ := srv.s3.ListObjects("mpca-locked", ""); len(objs) != 0 {
		t.Fatalf("denied bucket got %d objects", len(objs))
	}
	pcbenOK(t, ts, mpcaAPI, "GenerateDataSet", body("no-such-bucket", topic.ARN, day))

	// Topic, role and date problems fail the call.
	for name, b := range map[string]string{
		"missing topic": body("mpca-reports", "arn:aws:sns:us-east-1:123456789012:none", day),
		"future date":   body("mpca-reports", topic.ARN, time.Now().UTC().Add(72*time.Hour).Format("2006-01-02")),
		"bad role":      strings.Replace(body("mpca-reports", topic.ARN, day), "role/mca", "user/mca", 1),
		"bad type":      strings.Replace(body("mpca-reports", topic.ARN, day), "monthly_revenue_billing_and_revenue_data", "nope", 1),
	} {
		status, e := pcbenCall(t, ts, mpcaAPI, "GenerateDataSet", b)
		if status != http.StatusBadRequest || e["__type"] != "MarketplaceCommerceAnalyticsException" || e["message"] == nil {
			t.Errorf("%s: %d %v", name, status, e)
		}
	}
	tooMany := strings.Replace(body("mpca-reports", topic.ARN, day), `{"run":"1"}`, `{"a":"1","b":"1","c":"1","d":"1","e":"1","f":"1"}`, 1)
	pcbenFail(t, ts, mpcaAPI, "GenerateDataSet", tooMany, http.StatusBadRequest, "MarketplaceCommerceAnalyticsException")

	// Marketplace-signed traffic is not claimed by Commerce Analytics.
	resp := signedRequestWithService(t, http.MethodPost, ts.URL+"/", []byte(`{}`), map[string]string{
		"Content-Type": mpcaAPI.contentType, "X-Amz-Target": mpcaAPI.prefix + "GenerateDataSet",
	}, "aws-marketplace")
	if b := mustBody(t, resp); strings.Contains(string(b), "dataSetRequestId") || strings.Contains(string(b), "MarketplaceCommerceAnalyticsException") {
		t.Fatalf("aws-marketplace-signed request was served as MCA: %s", b)
	}
}
