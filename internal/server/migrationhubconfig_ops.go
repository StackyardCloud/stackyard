package server

type mhcfgOperation struct{ Name string }

// AWS Migration Hub Config operations, from the AWS CLI 2.42.1 model
// (botocore/data/migrationhub-config/2019-06-30/service-2.json); API reference:
// https://docs.aws.amazon.com/migrationhub-home-region/latest/APIReference/API_Operations.html
var mhcfgOperations = []mhcfgOperation{
	{Name: "CreateHomeRegionControl"},
	{Name: "DeleteHomeRegionControl"},
	{Name: "DescribeHomeRegionControls"},
	{Name: "GetHomeRegion"},
}
