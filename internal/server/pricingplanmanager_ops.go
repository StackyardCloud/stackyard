package server

type ppmOperation struct {
	Name   string
	Method string
	URI    string
}

// AWS Pricing Plan Manager operations sourced from:
// https://docs.aws.amazon.com/pricingplanmanager/latest/APIReference/API_Operations.html
var ppmOperations = []ppmOperation{
	{Name: "ApprovePaidSubscription", Method: "POST", URI: "/v1/ApprovePaidSubscription"},
	{Name: "AssociateResourcesToSubscription", Method: "POST", URI: "/v1/AssociateResourcesToSubscription"},
	{Name: "CancelSubscription", Method: "POST", URI: "/v1/CancelSubscription"},
	{Name: "CancelSubscriptionChange", Method: "POST", URI: "/v1/CancelSubscriptionChange"},
	{Name: "CreateSubscription", Method: "POST", URI: "/v1/CreateSubscription"},
	{Name: "DisassociateResourcesFromSubscription", Method: "POST", URI: "/v1/DisassociateResourcesFromSubscription"},
	{Name: "GetSubscription", Method: "POST", URI: "/v1/GetSubscription"},
	{Name: "ListSubscriptions", Method: "POST", URI: "/v1/ListSubscriptions"},
	{Name: "UpdateSubscription", Method: "POST", URI: "/v1/UpdateSubscription"},
}

var ppmOperationByName = func() map[string]bool {
	out := map[string]bool{}
	for _, op := range ppmOperations {
		out[op.Name] = true
	}
	return out
}()
