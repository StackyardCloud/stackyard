package server

type curOperation struct{ Name string }

// AWS Cost and Usage Report Service operations sourced from:
// https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_Operations_AWS_Cost_and_Usage_Report_Service.html
var curOperations = []curOperation{
	{Name: "DeleteReportDefinition"},
	{Name: "DescribeReportDefinitions"},
	{Name: "ListTagsForResource"},
	{Name: "ModifyReportDefinition"},
	{Name: "PutReportDefinition"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
}

var curOperationByName = func() map[string]bool {
	out := map[string]bool{}
	for _, op := range curOperations {
		out[op.Name] = true
	}
	return out
}()
