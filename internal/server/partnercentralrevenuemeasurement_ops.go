package server

// Operations sourced from:
// https://docs.aws.amazon.com/partner-central/latest/APIReference/API_Operations.html (API_prm_*)
var pcrmOperations = []cborOperation{
	{Name: "CreateMarketplaceRevenueShare"},
	{Name: "CreateMarketplaceRevenueShareAllocation"},
	{Name: "CreateRevenueAttribution"},
	{Name: "GetMarketplaceRevenueShare"},
	{Name: "GetMarketplaceRevenueShareAllocation"},
	{Name: "GetRevenueAttribution"},
	{Name: "GetRevenueAttributionAllocation"},
	{Name: "GetRevenueAttributionAllocationsTask"},
	{Name: "ListMarketplaceRevenueShareAllocations"},
	{Name: "ListMarketplaceRevenueShares"},
	{Name: "ListRevenueAttributionAllocations"},
	{Name: "ListRevenueAttributions"},
	{Name: "ListTagsForResource"},
	{Name: "StartRevenueAttributionAllocationsTask"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateMarketplaceRevenueShare"},
	{Name: "UpdateMarketplaceRevenueShareAllocation"},
	{Name: "UpdateRevenueAttribution"},
}
