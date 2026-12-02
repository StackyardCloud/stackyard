package server

// AWS Agent Registry data plane operations, from the AWS CLI 2.42.1 model
// (botocore/data/agent-registry/2025-12-01/service-2.json); API reference:
// https://docs.aws.amazon.com/agent-registry/latest/APIReference/API_Operations.html
var agrOperations = []rjdOp{
	{Name: "BatchGetDiscoverableRegistryRecord", Method: "POST", URI: "/discoverable-records-batch"},
	{Name: "ListDiscoverableRegistryRecords", Method: "POST", URI: "/registries/{registryId}/discoverable-records-list"},
	{Name: "SearchDiscoverableRegistryRecords", Method: "POST", URI: "/discoverable-records-search"},
}

// agrOperationsStatus is each operation's success status code.
var agrOperationsStatus = map[string]int{
	"BatchGetDiscoverableRegistryRecord": 200,
	"ListDiscoverableRegistryRecords":    200,
	"SearchDiscoverableRegistryRecords":  200,
}
