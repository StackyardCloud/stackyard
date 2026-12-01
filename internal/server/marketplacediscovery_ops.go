package server

type mpdiscOperation struct{ Name, URI string }

// AWS Marketplace Discovery operations (REST JSON, POST) sourced from:
// https://docs.aws.amazon.com/marketplace/latest/APIReference/API_Operations_AWS_Marketplace_Discovery.html
var mpdiscOperations = []mpdiscOperation{
	{Name: "GetListing", URI: "/2026-02-05/getListing"},
	{Name: "GetOffer", URI: "/2026-02-05/getOffer"},
	{Name: "GetOfferSet", URI: "/2026-02-05/getOfferSet"},
	{Name: "GetOfferTerms", URI: "/2026-02-05/getOfferTerms"},
	{Name: "GetProduct", URI: "/2026-02-05/getProduct"},
	{Name: "ListFulfillmentOptions", URI: "/2026-02-05/listFulfillmentOptions"},
	{Name: "ListListingAttributes", URI: "/2026-02-05/listListingAttributes"},
	{Name: "ListPurchaseOptions", URI: "/2026-02-05/listPurchaseOptions"},
	{Name: "SearchFacets", URI: "/2026-02-05/searchFacets"},
	{Name: "SearchListings", URI: "/2026-02-05/searchListings"},
}
