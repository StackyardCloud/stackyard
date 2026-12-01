package server

// Amazon Connect Outbound Campaigns operations sourced from:
// https://docs.aws.amazon.com/connect/latest/APIReference/API_Operations_Amazon_Connect_Outbound_Campaigns.html
var connectCampaignsOperations = []ccmpRESTOp{
	{Name: "CreateCampaign", Method: "PUT", URI: "/campaigns"},
	{Name: "DeleteCampaign", Method: "DELETE", URI: "/campaigns/{id}"},
	{Name: "DeleteConnectInstanceConfig", Method: "DELETE", URI: "/connect-instance/{connectInstanceId}/config"},
	{Name: "DeleteInstanceOnboardingJob", Method: "DELETE", URI: "/connect-instance/{connectInstanceId}/onboarding"},
	{Name: "DescribeCampaign", Method: "GET", URI: "/campaigns/{id}"},
	{Name: "GetCampaignState", Method: "GET", URI: "/campaigns/{id}/state"},
	{Name: "GetCampaignStateBatch", Method: "POST", URI: "/campaigns-state"},
	{Name: "GetConnectInstanceConfig", Method: "GET", URI: "/connect-instance/{connectInstanceId}/config"},
	{Name: "GetInstanceOnboardingJobStatus", Method: "GET", URI: "/connect-instance/{connectInstanceId}/onboarding"},
	{Name: "ListCampaigns", Method: "POST", URI: "/campaigns-summary"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{arn}"},
	{Name: "PauseCampaign", Method: "POST", URI: "/campaigns/{id}/pause"},
	{Name: "PutDialRequestBatch", Method: "PUT", URI: "/campaigns/{id}/dial-requests"},
	{Name: "ResumeCampaign", Method: "POST", URI: "/campaigns/{id}/resume"},
	{Name: "StartCampaign", Method: "POST", URI: "/campaigns/{id}/start"},
	{Name: "StartInstanceOnboardingJob", Method: "PUT", URI: "/connect-instance/{connectInstanceId}/onboarding"},
	{Name: "StopCampaign", Method: "POST", URI: "/campaigns/{id}/stop"},
	{Name: "TagResource", Method: "POST", URI: "/tags/{arn}"},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{arn}"},
	{Name: "UpdateCampaignDialerConfig", Method: "POST", URI: "/campaigns/{id}/dialer-config"},
	{Name: "UpdateCampaignName", Method: "POST", URI: "/campaigns/{id}/name"},
	{Name: "UpdateCampaignOutboundCallConfig", Method: "POST", URI: "/campaigns/{id}/outbound-call-config"},
}
