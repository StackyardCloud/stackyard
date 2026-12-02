package server

// AWS Account Access operations, from the AWS CLI 2.42.1 model
// (botocore/data/account-access/2018-05-10/service-2.json): name, HTTP binding and
// success status. API reference:
// https://docs.aws.amazon.com/account-access/latest/APIReference/API_Operations.html
var aaccRoutes = []aaccRoute{
	{Name: "CreateApplication", Method: "POST", URI: "/applications", Status: 200},
	{Name: "CreateEntitlement", Method: "POST", URI: "/entitlements", Status: 200},
	{Name: "DeleteApplication", Method: "DELETE", URI: "/applications/{applicationArn}", Status: 204},
	{Name: "DeleteEntitlement", Method: "DELETE", URI: "/entitlements/{entitlementId}", Status: 204},
	{Name: "GetApplication", Method: "GET", URI: "/applications/{applicationArn}", Status: 200},
	{Name: "GetEntitlement", Method: "GET", URI: "/entitlements/{entitlementId}", Status: 200},
	{Name: "ListApplications", Method: "POST", URI: "/applications-list", Status: 200},
	{Name: "ListEntitlements", Method: "POST", URI: "/entitlements-list", Status: 200},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{resourceArn}", Status: 200},
	{Name: "TagResource", Method: "POST", URI: "/tags/{resourceArn}", Status: 200},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{resourceArn}", Status: 200},
}
