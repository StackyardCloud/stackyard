package server

// AWS Sustainability operations, from the AWS CLI 2.42.1 model
// (botocore/data/sustainability/2018-05-10/service-2.json); API reference:
// https://docs.aws.amazon.com/sustainability/latest/APIReference/API_Operations.html
var sustOperations = []rjdOp{
	{Name: "GetEstimatedCarbonEmissions", Method: "POST", URI: "/v1/estimated-carbon-emissions"},
	{Name: "GetEstimatedCarbonEmissionsDimensionValues", Method: "POST", URI: "/v1/estimated-carbon-emissions-dimension-values"},
	{Name: "GetEstimatedWaterAllocation", Method: "POST", URI: "/v1/estimated-water-allocation"},
	{Name: "GetEstimatedWaterAllocationDimensionValues", Method: "POST", URI: "/v1/estimated-water-allocation-dimension-values"},
}
