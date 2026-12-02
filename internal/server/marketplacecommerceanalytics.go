package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/awsmodels"
	"github.com/stackyard/stackyard/internal/services/sns"
)

// AWS Marketplace Commerce Analytics: awsJson1_1, X-Amz-Target
// MarketplaceCommerceAnalytics20150701.*, signed marketplacecommerceanalytics,
// served through pcbenServe (partnercentralbenefits.go). A request writes the
// data set (a CSV with the data set's columns; Stackyard has no Marketplace
// sales, so it has no rows) and a metadata file into the caller's S3 bucket,
// authorized as the service principal for the caller, then publishes the
// outcome to the SNS topic. As in AWS, a role or topic problem fails the call;
// a bucket that is missing or refuses the write is reported through SNS.

const (
	mpcaServicePrincipal = "marketplacecommerceanalytics.amazonaws.com"
	mpcaMaxCustomValues  = 5
	mpcaMaxKey           = 1024
)

var mpcaAPI = &pcbenJSONAPI{
	prefix: "MarketplaceCommerceAnalytics20150701.", signing: "marketplacecommerceanalytics",
	host: "marketplacecommerceanalytics.", contentType: "application/x-amz-json-1.1",
	invalidCode: "MarketplaceCommerceAnalyticsException", msgKey: "message",
	model: awsmodels.MarketplaceCommerceAnalyticsModel,
}

var mpcaRoleArn = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[\w+=,.@/-]+$`)

func init() {
	mpcaAPI.handlers = map[string]pcbenHandler{
		"GenerateDataSet":        (*Server).mpcaGenerateDataSet,
		"StartSupportDataExport": (*Server).mpcaStartSupportDataExport,
	}
}

func (s *Server) handleMarketplaceCommerceAnalyticsJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.pcbenServe(w, r, mpcaAPI)
}

func mpcaFail(format string, args ...any) *pcbenErr {
	return pcbenErrorf(http.StatusBadRequest, "MarketplaceCommerceAnalyticsException", format, args...)
}

// mpcaColumns are the CSV header columns of each data set family.
func mpcaColumns(dataSetType string) string {
	for prefix, cols := range map[string]string{
		"customer_subscriber_":   "Customer AWS Account Number,Country,State,City,Zip Code,Email Domain,Product Code,Product Title,Subscription Start Date,Subscription End Date",
		"daily_business_":        "Date,Customer AWS Account Number,Product Title,Product Code,Usage Type,Quantity",
		"monthly_revenue_":       "Customer AWS Account Number,Product Title,Product Code,Customer Fees,AWS Fees,Refunds,Net Revenue,Currency",
		"disbursed_amount_":      "Disbursement Date,Product Title,Product Code,Customer AWS Account Number,Net Disbursed Amount,Currency",
		"customer_profile_":      "Segment,Customer Count",
		"sales_compensation_":    "Customer AWS Account Number,Product Code,Billed Revenue,Currency",
		"us_sales_and_use_tax_":  "Invoice ID,Line Item ID,Customer AWS Account Number,Tax Amount,Tax Jurisdiction",
		"customer_support_":      "Customer AWS Account Number,Product Code,Contact Name,Contact Email,Contact Phone",
		"test_customer_support_": "Customer AWS Account Number,Product Code,Contact Name,Contact Email,Contact Phone",
	} {
		if strings.HasPrefix(dataSetType, prefix) {
			return cols
		}
	}
	return "Customer AWS Account Number,Product Code"
}

func (s *Server) mpcaGenerateDataSet(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.mpcaDeliver(req, "dataSetPublicationDate")
}

func (s *Server) mpcaStartSupportDataExport(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.mpcaDeliver(req, "fromDate")
}

func (s *Server) mpcaDeliver(req pcbenRequest, dateKey string) (map[string]any, *pcbenErr) {
	in := req.in
	date, _, err := pcbenTime(in, dateKey)
	if err != nil {
		return nil, mpcaFail("%s is not a valid timestamp", dateKey)
	}
	if date.After(req.now) {
		return nil, mpcaFail("%s can't be in the future", dateKey)
	}
	if !mpcaRoleArn.MatchString(pcbenStr(in, "roleNameArn")) {
		return nil, mpcaFail("roleNameArn must be an IAM role ARN")
	}
	custom := pcbenMap(in, "customerDefinedValues")
	if len(custom) > mpcaMaxCustomValues {
		return nil, mpcaFail("customerDefinedValues can hold at most %d entries", mpcaMaxCustomValues)
	}
	topic := pcbenStr(in, "snsTopicArn")
	if _, err := s.sns.GetTopic(topic); err != nil {
		return nil, mpcaFail("SNS topic %s does not exist or is not accessible", topic)
	}
	dataSetType, bucket := pcbenStr(in, "dataSetType"), pcbenStr(in, "destinationS3BucketName")
	prefix := strings.Trim(pcbenStr(in, "destinationS3Prefix"), "/")
	if prefix != "" {
		prefix += "/"
	}
	key := prefix + dataSetType + "_" + date.Format("2006-01-02") + ".csv"
	metaKey := key + ".meta.json"
	if len(metaKey) > mpcaMaxKey {
		return nil, mpcaFail("destinationS3Prefix is too long")
	}
	id := uuid.NewString()
	note := map[string]any{"dataSetRequestId": id}
	if len(custom) > 0 {
		note["customerDefinedValues"] = custom
	}
	if diag := s.mpcaWrite(req, bucket, key, metaKey, id, dataSetType, date); diag != "" {
		note["diagnostics"] = diag
	} else {
		note["dataSetS3Location"] = map[string]any{"bucket": bucket, "key": key}
		note["dataSetMetaDataS3Location"] = map[string]any{"bucket": bucket, "key": metaKey}
	}
	msg, _ := json.Marshal(note)
	if _, err := s.sns.Publish(sns.PublishInput{TopicARN: topic, Message: string(msg)}); err != nil {
		return nil, mpcaFail("publishing to SNS topic %s failed", topic)
	}
	return map[string]any{"dataSetRequestId": id}, nil
}

// mpcaWrite writes the data set and its metadata; it returns why it couldn't.
func (s *Server) mpcaWrite(req pcbenRequest, bucket, key, metaKey, id, dataSetType string, date time.Time) string {
	if _, err := s.s3.GetBucket(bucket); err != nil {
		return "The destination bucket " + bucket + " does not exist."
	}
	for _, k := range []string{key, metaKey} {
		if !s.authorizeServiceS3As(req.caller, mpcaServicePrincipal, bucket, k, "s3:PutObject") {
			return "Access denied writing to s3://" + bucket + "/" + k + "."
		}
	}
	meta, _ := json.Marshal(map[string]any{"dataSetRequestId": id, "dataSetType": dataSetType,
		"dataSetDate": date.Format("2006-01-02"), "generatedAt": req.now.Format(time.RFC3339), "rowCount": 0})
	if _, err := s.s3.PutObject(bucket, key, "text/csv", []byte(mpcaColumns(dataSetType)+"\n"), nil, "", ""); err != nil {
		return "Writing s3://" + bucket + "/" + key + " failed."
	}
	if _, err := s.s3.PutObject(bucket, metaKey, "application/json", meta, nil, "", ""); err != nil {
		return "Writing s3://" + bucket + "/" + metaKey + " failed."
	}
	return ""
}
