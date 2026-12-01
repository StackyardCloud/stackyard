package server

// AWS Lambda Core operations, from the AWS CLI 2.42.1 model
// (botocore/data/lambda-core/2026-04-30/service-2.json), mirrored at
// https://github.com/aws/aws-cli/blob/v2/awscli/botocore/data/lambda-core/2026-04-30/service-2.json
var lcoreOperations = []lcoreOp{
	{Name: "CreateNetworkConnector", Method: "POST", URI: "/2026-04-04/network-connectors", Status: 202},
	{Name: "CreateRuntime", Method: "POST", URI: "/2026-10-01/runtimes", Status: 202},
	{Name: "CreateRuntimeAlias", Method: "POST", URI: "/2026-10-01/runtimes/{RuntimeName}/aliases", Status: 201},
	{Name: "CreateRuntimeVersion", Method: "POST", URI: "/2026-10-01/runtimes/{RuntimeName}/versions", Status: 201},
	{Name: "DeleteNetworkConnector", Method: "DELETE", URI: "/2026-04-04/network-connectors/{Identifier}", Status: 202},
	{Name: "DeleteRuntime", Method: "DELETE", URI: "/2026-10-01/runtimes/{RuntimeName}", Status: 202},
	{Name: "DeleteRuntimeAlias", Method: "DELETE", URI: "/2026-10-01/runtimes/{RuntimeName}/aliases/{Name}", Status: 202},
	{Name: "DeleteRuntimeVersion", Method: "DELETE", URI: "/2026-10-01/runtimes/{RuntimeName}/versions/{Name}", Status: 202},
	{Name: "GetNetworkConnector", Method: "GET", URI: "/2026-04-04/network-connectors/{Identifier}", Status: 200},
	{Name: "GetRuntime", Method: "GET", URI: "/2026-10-01/runtimes/{RuntimeName}", Status: 200},
	{Name: "GetRuntimeAlias", Method: "GET", URI: "/2026-10-01/runtimes/{RuntimeName}/aliases/{Name}", Status: 200},
	{Name: "GetRuntimeVersion", Method: "GET", URI: "/2026-10-01/runtimes/{RuntimeName}/versions/{Name}", Status: 200},
	{Name: "ListNetworkConnectorVersions", Method: "GET", URI: "/2026-04-04/network-connectors/{Identifier}/versions", Status: 200},
	{Name: "ListNetworkConnectors", Method: "GET", URI: "/2026-04-04/network-connectors", Status: 200},
	{Name: "ListRuntimeAliases", Method: "GET", URI: "/2026-10-01/runtimes/{RuntimeName}/aliases", Status: 200},
	{Name: "ListRuntimeVersions", Method: "GET", URI: "/2026-10-01/runtimes/{RuntimeName}/versions", Status: 200},
	{Name: "ListRuntimes", Method: "GET", URI: "/2026-10-01/runtimes", Status: 200},
	{Name: "RestoreRuntime", Method: "POST", URI: "/2026-10-01/runtimes/{RuntimeName}/restore", Status: 200},
	{Name: "UpdateNetworkConnector", Method: "PUT", URI: "/2026-04-04/network-connectors/{Identifier}", Status: 202},
	{Name: "UpdateRuntime", Method: "PUT", URI: "/2026-10-01/runtimes/{RuntimeName}", Status: 200},
	{Name: "UpdateRuntimeAlias", Method: "PUT", URI: "/2026-10-01/runtimes/{RuntimeName}/aliases/{Name}", Status: 200},
	{Name: "UpdateRuntimeVersion", Method: "PATCH", URI: "/2026-10-01/runtimes/{RuntimeName}/versions/{Name}", Status: 200},
}
