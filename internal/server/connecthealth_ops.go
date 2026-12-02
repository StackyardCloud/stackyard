package server

// Amazon Connect Health operations sourced from:
// https://docs.aws.amazon.com/connecthealth/latest/APIReference/API_Operations.html
var connectHealthOperations = []ccmpRESTOp{
	{Name: "ActivateSubscription", Method: "POST", URI: "/domains/{domainId}/subscriptions/{subscriptionId}/activate"},
	{Name: "CreateDataset", Method: "POST", URI: "/domains/{domainId}/datasets", Status: 201},
	{Name: "CreateDomain", Method: "POST", URI: "/domain", Status: 201},
	{Name: "CreateSubscription", Method: "POST", URI: "/domains/{domainId}/subscriptions", Status: 201},
	{Name: "DeactivateSubscription", Method: "POST", URI: "/domains/{domainId}/subscriptions/{subscriptionId}/deactivate"},
	{Name: "DeleteDataset", Method: "DELETE", URI: "/domains/{domainId}/datasets/{datasetId}", Status: 202},
	{Name: "DeleteDomain", Method: "DELETE", URI: "/domain/{domainId}"},
	{Name: "GetDataset", Method: "GET", URI: "/domains/{domainId}/datasets/{datasetId}"},
	{Name: "GetDomain", Method: "GET", URI: "/domain/{domainId}"},
	{Name: "GetMedicalCodingJob", Method: "GET", URI: "/domain/{domainId}/medical-coding-job/{jobId}"},
	{Name: "GetMedicalScribeListeningSession", Method: "GET", URI: "/medical-scribe-stream/domain/{domainId}/subscription/{subscriptionId}/session/{sessionId}"},
	{Name: "GetPatientInsightsJob", Method: "GET", URI: "/domain/{domainId}/patient-insights-job/{jobId}"},
	{Name: "GetSubscription", Method: "GET", URI: "/domains/{domainId}/subscriptions/{subscriptionId}"},
	{Name: "ListDatasets", Method: "GET", URI: "/domains/{domainId}/datasets"},
	{Name: "ListDomains", Method: "GET", URI: "/domain"},
	{Name: "ListSubscriptions", Method: "GET", URI: "/domains/{domainId}/subscriptions"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{resourceArn}"},
	{Name: "StartMedicalCodingJob", Method: "POST", URI: "/domain/{domainId}/medical-coding-job"},
	{Name: "StartMedicalScribeListeningSession", Method: "POST", URI: "/medical-scribe-stream/"},
	{Name: "StartPatientInsightsJob", Method: "POST", URI: "/domain/{domainId}/patient-insights-job"},
	{Name: "SubmitFeedback", Method: "POST", URI: "/domain/{domainId}/feedback", Status: 202},
	{Name: "TagResource", Method: "POST", URI: "/tags/{resourceArn}", Status: 204},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{resourceArn}", Status: 204},
}
