package server

type pcchanOperation struct{ Name string }

// AWS Partner Central Channel operations sourced from:
// https://docs.aws.amazon.com/partner-central/latest/APIReference/API_Operations.html (API_channel_*)
var pcchanOperations = []pcchanOperation{
	{Name: "AcceptChannelHandshake"},
	{Name: "CancelChannelContract"},
	{Name: "CancelChannelHandshake"},
	{Name: "CreateChannelContract"},
	{Name: "CreateChannelHandshake"},
	{Name: "CreateProgramManagementAccount"},
	{Name: "CreateRelationship"},
	{Name: "DeleteProgramManagementAccount"},
	{Name: "DeleteRelationship"},
	{Name: "GetChannelContract"},
	{Name: "GetRelationship"},
	{Name: "ListChannelContracts"},
	{Name: "ListChannelHandshakes"},
	{Name: "ListProgramManagementAccounts"},
	{Name: "ListRelationships"},
	{Name: "ListTagsForResource"},
	{Name: "RejectChannelHandshake"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateProgramManagementAccount"},
	{Name: "UpdateRelationship"},
}
