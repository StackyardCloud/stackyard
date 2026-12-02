package server

// AWS User Experience Customization (UXC) operations, from the AWS CLI 2.42.1
// model (botocore/data/uxc/2024-07-01/service-2.json); API reference:
// https://docs.aws.amazon.com/awsconsolehelpdocs/latest/APIReference/API_Operations.html
var uxcOperations = []rjdOp{
	{Name: "GetAccountCustomizations", Method: "GET", URI: "/v1/account-customizations"},
	{Name: "ListServices", Method: "GET", URI: "/v1/services"},
	{Name: "UpdateAccountCustomizations", Method: "PATCH", URI: "/v1/account-customizations"},
}
