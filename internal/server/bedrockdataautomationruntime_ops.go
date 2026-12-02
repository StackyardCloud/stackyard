package server

type bdarOperation struct{ Name string }

// Runtime for Amazon Bedrock Data Automation operations sourced from:
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_Operations_Runtime_for_Amazon_Bedrock_Data_Automation.html
var bdarOperations = []bdarOperation{
	{Name: "GetDataAutomationStatus"},
	{Name: "InvokeDataAutomation"},
	{Name: "InvokeDataAutomationAsync"},
	{Name: "ListTagsForResource"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
}
