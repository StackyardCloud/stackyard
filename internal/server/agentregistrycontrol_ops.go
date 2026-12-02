package server

// AWS Agent Registry control plane operations, from the AWS CLI 2.42.1 model
// (botocore/data/agent-registry-control/2025-12-01/service-2.json); API reference:
// https://docs.aws.amazon.com/agent-registry-control/latest/APIReference/API_Operations.html
var agrcOperations = []rjdOp{
	{Name: "AssociatePublisher", Method: "POST", URI: "/associations"},
	{Name: "CreatePublisher", Method: "POST", URI: "/publishers"},
	{Name: "CreateRegistry", Method: "POST", URI: "/registries"},
	{Name: "CreateRegistryRecord", Method: "POST", URI: "/registries/{registryId}/records"},
	{Name: "DeletePublisher", Method: "DELETE", URI: "/publishers/{publisherArn}"},
	{Name: "DeleteRegistry", Method: "DELETE", URI: "/registries/{registryId}"},
	{Name: "DeleteRegistryRecord", Method: "DELETE", URI: "/registries/{registryId}/records/{recordId}"},
	{Name: "DisassociatePublisher", Method: "DELETE", URI: "/associations/{recordArn+}"},
	{Name: "GetPublisher", Method: "GET", URI: "/publishers/{publisherArn}"},
	{Name: "GetRegistry", Method: "GET", URI: "/registries/{registryId}"},
	{Name: "GetRegistryRecord", Method: "GET", URI: "/registries/{registryId}/records/{recordId}"},
	{Name: "ListPublisherAssociations", Method: "GET", URI: "/associations"},
	{Name: "ListPublishers", Method: "GET", URI: "/publishers"},
	{Name: "ListRegistries", Method: "POST", URI: "/registries-list"},
	{Name: "ListRegistryRecords", Method: "POST", URI: "/registries/{registryId}/records-list"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{resourceArn+}"},
	{Name: "SubmitRegistryRecordForApproval", Method: "POST", URI: "/registries/{registryId}/records/{recordId}/submit-for-approval"},
	{Name: "TagResource", Method: "POST", URI: "/tags/{resourceArn+}"},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{resourceArn+}"},
	{Name: "UpdatePublisherAssociationApprovalStatus", Method: "PATCH", URI: "/associations/{recordArn+}"},
	{Name: "UpdateRegistry", Method: "PATCH", URI: "/registries/{registryId}"},
	{Name: "UpdateRegistryRecord", Method: "PATCH", URI: "/registries/{registryId}/records/{recordId}"},
	{Name: "UpdateRegistryRecordStatus", Method: "PATCH", URI: "/registries/{registryId}/records/{recordId}/status"},
	{Name: "ValidatePublisher", Method: "POST", URI: "/publishers/{publisherArn}/verification"},
}

// agrcOperationsStatus is each operation's success status code.
var agrcOperationsStatus = map[string]int{
	"AssociatePublisher":                       201,
	"CreatePublisher":                          201,
	"CreateRegistry":                           202,
	"CreateRegistryRecord":                     202,
	"DeletePublisher":                          204,
	"DeleteRegistry":                           202,
	"DeleteRegistryRecord":                     200,
	"DisassociatePublisher":                    204,
	"GetPublisher":                             200,
	"GetRegistry":                              200,
	"GetRegistryRecord":                        200,
	"ListPublisherAssociations":                200,
	"ListPublishers":                           200,
	"ListRegistries":                           200,
	"ListRegistryRecords":                      200,
	"ListTagsForResource":                      200,
	"SubmitRegistryRecordForApproval":          202,
	"TagResource":                              204,
	"UntagResource":                            204,
	"UpdatePublisherAssociationApprovalStatus": 200,
	"UpdateRegistry":                           202,
	"UpdateRegistryRecord":                     202,
	"UpdateRegistryRecordStatus":               202,
	"ValidatePublisher":                        200,
}
