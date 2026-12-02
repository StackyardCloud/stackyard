package server

// Lambda Web operations, from the AWS CLI 2.42.1 model
// (botocore/data/lambda-web/2025-03-07/service-2.json), mirrored at
// https://github.com/aws/aws-cli/blob/v2/awscli/botocore/data/lambda-web/2025-03-07/service-2.json
var lwebOperations = []lcoreOp{
	{Name: "CreateWebFunction", Method: "PUT", URI: "/2025-03-07/web-functions", Status: 202},
	{Name: "CreateWebFunctionEndpoint", Method: "PUT", URI: "/2025-03-07/web-functions/{functionName}/endpoints", Status: 202},
	{Name: "CreateWebFunctionRevision", Method: "POST", URI: "/2025-03-07/web-functions/{functionName}/revisions", Status: 202},
	{Name: "DeleteResourcePolicy", Method: "DELETE", URI: "/2025-03-07/resource-policy/{resourceArn}", Status: 204},
	{Name: "DeleteWebFunction", Method: "DELETE", URI: "/2025-03-07/web-functions/{functionName}", Status: 204},
	{Name: "DeleteWebFunctionEndpoint", Method: "DELETE", URI: "/2025-03-07/web-functions/{functionName}/endpoints/{endpointName}", Status: 204},
	{Name: "DeleteWebFunctionRevision", Method: "DELETE", URI: "/2025-03-07/web-functions/{functionName}/revisions/{revisionId}", Status: 204},
	{Name: "GetResourcePolicy", Method: "GET", URI: "/2025-03-07/resource-policy/{resourceArn}", Status: 200},
	{Name: "GetWebAccountSettings", Method: "GET", URI: "/2025-03-07/web-account-settings", Status: 200},
	{Name: "GetWebFunction", Method: "GET", URI: "/2025-03-07/web-functions/{functionName}", Status: 200},
	{Name: "GetWebFunctionEndpoint", Method: "GET", URI: "/2025-03-07/web-functions/{functionName}/endpoints/{endpointName}", Status: 200},
	{Name: "GetWebFunctionRevision", Method: "GET", URI: "/2025-03-07/web-functions/{functionName}/revisions/{revisionId}", Status: 200},
	{Name: "ListTags", Method: "GET", URI: "/2025-03-07/tags/{resource}", Status: 200},
	{Name: "ListWebFunctionEndpoints", Method: "POST", URI: "/2025-03-07/web-functions/{functionName}/list-endpoints", Status: 200},
	{Name: "ListWebFunctionRevisions", Method: "POST", URI: "/2025-03-07/web-functions/{functionName}/list-revisions", Status: 200},
	{Name: "ListWebFunctions", Method: "POST", URI: "/2025-03-07/web-functions", Status: 200},
	{Name: "PutResourcePolicy", Method: "PUT", URI: "/2025-03-07/resource-policy/{resourceArn}", Status: 200},
	{Name: "TagResource", Method: "POST", URI: "/2025-03-07/tags/{resource}", Status: 204},
	{Name: "UntagResource", Method: "DELETE", URI: "/2025-03-07/tags/{resource}", Status: 204},
	{Name: "UpdateWebFunctionEndpoint", Method: "PATCH", URI: "/2025-03-07/web-functions/{functionName}/endpoints/{endpointName}", Status: 202},
}
