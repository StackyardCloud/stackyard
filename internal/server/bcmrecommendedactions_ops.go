package server

type braOperation struct{ Name string }

// AWS Billing and Cost Management Recommended Actions operations sourced from:
// https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_Operations_AWS_Billing_and_Cost_Management_Recommended_Actions.html
var braOperations = []braOperation{
	{Name: "ListRecommendedActions"},
}

var braOperationByName = func() map[string]bool {
	out := map[string]bool{}
	for _, op := range braOperations {
		out[op.Name] = true
	}
	return out
}()
