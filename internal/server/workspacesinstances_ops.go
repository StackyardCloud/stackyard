package server

// Amazon WorkSpaces Instances operations sourced from:
// https://docs.aws.amazon.com/workspaces-instances/latest/api/API_Operations.html
var wsiOperations = []cborOperation{
	{Name: "AssociateVolume"},
	{Name: "CreateVolume"},
	{Name: "CreateWorkspaceInstance"},
	{Name: "DeleteVolume"},
	{Name: "DeleteWorkspaceInstance"},
	{Name: "DisassociateVolume"},
	{Name: "GetWorkspaceInstance"},
	{Name: "ListInstanceTypes"},
	{Name: "ListRegions"},
	{Name: "ListTagsForResource"},
	{Name: "ListWorkspaceInstances"},
	{Name: "ModifyVolume"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
}
