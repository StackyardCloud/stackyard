package server

type prcOperation struct{ Name string }

// AWS Price List Service operations sourced from:
// https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_Operations_AWS_Price_List_Service.html
var prcOperations = []prcOperation{
	{Name: "DescribeServices"},
	{Name: "GetAttributeValues"},
	{Name: "GetPriceListFileUrl"},
	{Name: "GetProducts"},
	{Name: "ListPriceLists"},
}

var prcOperationByName = func() map[string]bool {
	out := map[string]bool{}
	for _, op := range prcOperations {
		out[op.Name] = true
	}
	return out
}()
