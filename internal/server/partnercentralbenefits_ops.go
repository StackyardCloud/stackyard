package server

type pcbenOperation struct{ Name string }

// AWS Partner Central Benefits operations sourced from:
// https://docs.aws.amazon.com/partner-central/latest/APIReference/API_Operations.html (API_benefits_*)
var pcbenOperations = []pcbenOperation{
	{Name: "AmendBenefitApplication"},
	{Name: "AssociateBenefitApplicationResource"},
	{Name: "CancelBenefitApplication"},
	{Name: "CreateBenefitApplication"},
	{Name: "DisassociateBenefitApplicationResource"},
	{Name: "GetBenefit"},
	{Name: "GetBenefitAllocation"},
	{Name: "GetBenefitApplication"},
	{Name: "ListBenefitAllocations"},
	{Name: "ListBenefitApplications"},
	{Name: "ListBenefits"},
	{Name: "ListTagsForResource"},
	{Name: "RecallBenefitApplication"},
	{Name: "SubmitBenefitApplication"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateBenefitApplication"},
}
