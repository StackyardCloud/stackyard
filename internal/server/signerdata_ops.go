package server

// AWS Signer Data Plane operations, from the AWS CLI 2.42.1 model
// (botocore/data/signer-data/2017-08-25/service-2.json): name, HTTP binding and
// success status. API reference:
// https://docs.aws.amazon.com/signer/latest/api/API_GetRevocationStatus.html
var sgndRoutes = []aaccRoute{
	{Name: "GetRevocationStatus", Method: "GET", URI: "/revocations", Status: 200},
}
