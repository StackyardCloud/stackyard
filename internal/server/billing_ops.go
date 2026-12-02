package server

type billOperation struct{ Name string }

// AWS Billing operations sourced from:
// https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_Operations_AWS_Billing.html
var billOperations = []billOperation{
	{Name: "AssociateContract"},
	{Name: "AssociateSourceViews"},
	{Name: "CancelContractualInvestmentAttestation"},
	{Name: "CreateBillingView"},
	{Name: "CreateContractualInvestmentAttestation"},
	{Name: "DeleteBillingView"},
	{Name: "DisassociateContract"},
	{Name: "DisassociateSourceViews"},
	{Name: "GetBillingPreferences"},
	{Name: "GetBillingView"},
	{Name: "GetContractInformation"},
	{Name: "GetCreditAllocationHistory"},
	{Name: "GetCredits"},
	{Name: "GetEnterpriseSupportChargeSummary"},
	{Name: "GetEnterpriseSupportContractDetails"},
	{Name: "GetResourcePolicy"},
	{Name: "ListBillingViewSegments"},
	{Name: "ListBillingViews"},
	{Name: "ListBusinessSupportAccountCharges"},
	{Name: "ListBusinessSupportSubscriptionHistory"},
	{Name: "ListContracts"},
	{Name: "ListContractualInvestmentAttestations"},
	{Name: "ListContractualInvestmentSummaries"},
	{Name: "ListContractualInvestments"},
	{Name: "ListEnterpriseSupportLinkedAccountCharges"},
	{Name: "ListSourceViewsForBillingView"},
	{Name: "ListTagsForResource"},
	{Name: "RedeemCredits"},
	{Name: "SplitCredit"},
	{Name: "TagResource"},
	{Name: "TransferCredit"},
	{Name: "UntagResource"},
	{Name: "UpdateBillingPreferences"},
	{Name: "UpdateBillingView"},
}

var billOperationByName = func() map[string]bool {
	out := map[string]bool{}
	for _, op := range billOperations {
		out[op.Name] = true
	}
	return out
}()
