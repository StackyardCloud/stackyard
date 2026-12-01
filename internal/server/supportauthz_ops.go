package server

// AWS SupportAuthZ operations, from the AWS CLI 2.42.1 model
// (botocore/data/supportauthz/2026-06-30/service-2.json): name, HTTP binding and
// success status. API reference:
// https://docs.aws.amazon.com/supportauthz/latest/APIReference/API_Operations.html
var sauthzRoutes = []aaccRoute{
	{Name: "CreateSupportPermit", Method: "POST", URI: "/support-permits", Status: 200},
	{Name: "DeleteSupportPermit", Method: "DELETE", URI: "/support-permits/{supportPermitIdentifier}", Status: 200},
	{Name: "GetAction", Method: "GET", URI: "/actions/{action}", Status: 200},
	{Name: "GetSupportPermit", Method: "GET", URI: "/support-permits/{supportPermitIdentifier}", Status: 200},
	{Name: "ListActions", Method: "GET", URI: "/actions", Status: 200},
	{Name: "ListSupportPermitRequests", Method: "GET", URI: "/support-permit-requests", Status: 200},
	{Name: "ListSupportPermits", Method: "GET", URI: "/support-permits", Status: 200},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{resourceArn}", Status: 200},
	{Name: "RejectSupportPermitRequest", Method: "PUT", URI: "/support-permit-requests/{requestArn}/reject", Status: 200},
	{Name: "TagResource", Method: "POST", URI: "/tags/{resourceArn}", Status: 204},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{resourceArn}", Status: 204},
}
