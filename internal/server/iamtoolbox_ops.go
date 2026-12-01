package server

// IAM Toolbox operations, from the AWS CLI 2.42.1 model
// (botocore/data/iam-toolbox/2018-05-10/service-2.json): name, HTTP binding and
// success status. API reference:
// https://docs.aws.amazon.com/iam-toolbox/latest/APIReference/API_Operations.html
var iamtbRoutes = []aaccRoute{
	{Name: "GetRequestAuthorizationDetails", Method: "GET", URI: "/authorization-details/{authorizationId}", Status: 200},
	{Name: "GetRequestAuthorizationPolicy", Method: "GET", URI: "/authorization-details/{authorizationId}/policy", Status: 200},
}
