package server

type mpcaOperation struct{ Name string }

// AWS Marketplace Commerce Analytics operations, from the AWS CLI 2.42.1 model
// (the service has no per-operation API reference pages); see
// https://docs.aws.amazon.com/marketplace/latest/userguide/commerce-analytics-service.html
var mpcaOperations = []mpcaOperation{
	{Name: "GenerateDataSet"},
	{Name: "StartSupportDataExport"},
}
