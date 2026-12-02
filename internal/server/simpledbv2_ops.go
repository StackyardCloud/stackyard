package server

// Amazon SimpleDB v2 operations, from the AWS CLI 2.42.1 model
// (botocore/data/simpledbv2/2025-09-26/service-2.json); API reference:
// https://docs.aws.amazon.com/AmazonSimpleDB/latest/DeveloperGuide/SDB_API_Operations.html
var sdb2Operations = []rjdOp{
	{Name: "GetExport", Method: "POST", URI: "/v2/GetExport"},
	{Name: "ListExports", Method: "POST", URI: "/v2/ListExports"},
	{Name: "StartDomainExport", Method: "POST", URI: "/v2/StartDomainExport"},
}
