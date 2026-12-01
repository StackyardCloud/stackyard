package server

// AWS Account Access Runtime operations, from the AWS CLI 2.42.1 model
// (botocore/data/account-access-runtime/2018-05-10/service-2.json): name, HTTP binding and
// success status. API reference:
// https://docs.aws.amazon.com/account-access-runtime/latest/APIReference/API_<Operation>.html
var aartRoutes = []aaccRoute{
	{Name: "GetRoleCredentials", Method: "GET", URI: "/access/credentials", Status: 200},
	{Name: "ListRoles", Method: "GET", URI: "/access", Status: 200},
}
