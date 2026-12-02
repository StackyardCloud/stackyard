package server

// AWS Interconnect operations sourced from:
// https://docs.aws.amazon.com/interconnect/latest/api/API_Operations.html
var icxOperations = []cborOperation{
	{Name: "AcceptConnectionProposal"},
	{Name: "CreateConnection"},
	{Name: "DeleteConnection"},
	{Name: "DescribeConnectionProposal"},
	{Name: "GetConnection"},
	{Name: "GetEnvironment"},
	{Name: "ListAttachPoints"},
	{Name: "ListConnections"},
	{Name: "ListEnvironments"},
	{Name: "ListTagsForResource"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateConnection"},
}
