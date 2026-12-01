package server

// Lambda MicroVMs operations, from the AWS CLI 2.42.1 model
// (botocore/data/lambda-microvms/2025-09-09/service-2.json), mirrored at
// https://github.com/aws/aws-cli/blob/v2/awscli/botocore/data/lambda-microvms/2025-09-09/service-2.json
var lmvmOperations = []lcoreOp{
	{Name: "CreateMicrovmAuthToken", Method: "POST", URI: "/2025-09-09/microvms/{microvmIdentifier}/auth-token", Status: 200},
	{Name: "CreateMicrovmImage", Method: "POST", URI: "/2025-09-09/microvm-images", Status: 201},
	{Name: "CreateMicrovmShellAuthToken", Method: "POST", URI: "/2025-09-09/microvms/{microvmIdentifier}/shell-auth-token", Status: 200},
	{Name: "DeleteMicrovmImage", Method: "DELETE", URI: "/2025-09-09/microvm-images/{imageIdentifier}", Status: 200},
	{Name: "DeleteMicrovmImageVersion", Method: "DELETE", URI: "/2025-09-09/microvm-images/{imageIdentifier}/versions/{imageVersion}", Status: 200},
	{Name: "GetMicrovm", Method: "GET", URI: "/2025-09-09/microvms/{microvmIdentifier}", Status: 200},
	{Name: "GetMicrovmImage", Method: "GET", URI: "/2025-09-09/microvm-images/{imageIdentifier}", Status: 200},
	{Name: "GetMicrovmImageBuild", Method: "GET", URI: "/2025-09-09/microvm-images/{imageIdentifier}/versions/{imageVersion}/builds/{buildId}", Status: 200},
	{Name: "GetMicrovmImageVersion", Method: "GET", URI: "/2025-09-09/microvm-images/{imageIdentifier}/versions/{imageVersion}", Status: 200},
	{Name: "ListManagedMicrovmImageVersions", Method: "GET", URI: "/2025-09-09/managed-microvm-images/{imageIdentifier}/versions", Status: 200},
	{Name: "ListManagedMicrovmImages", Method: "GET", URI: "/2025-09-09/managed-microvm-images", Status: 200},
	{Name: "ListMicrovmImageBuilds", Method: "GET", URI: "/2025-09-09/microvm-images/{imageIdentifier}/versions/{imageVersion}/builds", Status: 200},
	{Name: "ListMicrovmImageVersions", Method: "GET", URI: "/2025-09-09/microvm-images/{imageIdentifier}/versions", Status: 200},
	{Name: "ListMicrovmImages", Method: "GET", URI: "/2025-09-09/microvm-images", Status: 200},
	{Name: "ListMicrovms", Method: "GET", URI: "/2025-09-09/microvms", Status: 200},
	{Name: "ListTags", Method: "GET", URI: "/2017-03-31/tags/{Resource}", Status: 200},
	{Name: "ResumeMicrovm", Method: "POST", URI: "/2025-09-09/microvms/{microvmIdentifier}/resume", Status: 200},
	{Name: "RunMicrovm", Method: "POST", URI: "/2025-09-09/microvms", Status: 200},
	{Name: "SuspendMicrovm", Method: "POST", URI: "/2025-09-09/microvms/{microvmIdentifier}/suspend", Status: 200},
	{Name: "TagResource", Method: "POST", URI: "/2017-03-31/tags/{Resource}", Status: 204},
	{Name: "TerminateMicrovm", Method: "DELETE", URI: "/2025-09-09/microvms/{microvmIdentifier}", Status: 200},
	{Name: "UntagResource", Method: "DELETE", URI: "/2017-03-31/tags/{Resource}", Status: 204},
	{Name: "UpdateMicrovmImage", Method: "PUT", URI: "/2025-09-09/microvm-images/{imageIdentifier}", Status: 200},
	{Name: "UpdateMicrovmImageVersion", Method: "PATCH", URI: "/2025-09-09/microvm-images/{imageIdentifier}/versions/{imageVersion}", Status: 200},
}
