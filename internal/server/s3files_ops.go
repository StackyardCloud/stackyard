package server

// Amazon S3 Files operations, from the AWS CLI 2.42.1 model
// (botocore/data/s3files/2025-05-05/service-2.json).
var s3fOperations = []slrOp{
	{Name: "CreateAccessPoint", Method: "PUT", URI: "/access-points"},
	{Name: "CreateFileSystem", Method: "PUT", URI: "/file-systems", Status: 201},
	{Name: "CreateMountTarget", Method: "PUT", URI: "/mount-targets"},
	{Name: "DeleteAccessPoint", Method: "DELETE", URI: "/access-points/{accessPointId}", Status: 204},
	{Name: "DeleteFileSystem", Method: "DELETE", URI: "/file-systems/{fileSystemId}", Status: 204},
	{Name: "DeleteFileSystemPolicy", Method: "DELETE", URI: "/file-systems/{fileSystemId}/policy", Status: 204},
	{Name: "DeleteMountTarget", Method: "DELETE", URI: "/mount-targets/{mountTargetId}", Status: 204},
	{Name: "GetAccessPoint", Method: "GET", URI: "/access-points/{accessPointId}"},
	{Name: "GetFileSystem", Method: "GET", URI: "/file-systems/{fileSystemId}"},
	{Name: "GetFileSystemPolicy", Method: "GET", URI: "/file-systems/{fileSystemId}/policy"},
	{Name: "GetMountTarget", Method: "GET", URI: "/mount-targets/{mountTargetId}"},
	{Name: "GetSynchronizationConfiguration", Method: "GET", URI: "/file-systems/{fileSystemId}/synchronization-configuration"},
	{Name: "ListAccessPoints", Method: "GET", URI: "/access-points"},
	{Name: "ListFileSystems", Method: "GET", URI: "/file-systems"},
	{Name: "ListMountTargets", Method: "GET", URI: "/mount-targets"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/resource-tags/{resourceId}"},
	{Name: "PutFileSystemPolicy", Method: "PUT", URI: "/file-systems/{fileSystemId}/policy"},
	{Name: "PutSynchronizationConfiguration", Method: "PUT", URI: "/file-systems/{fileSystemId}/synchronization-configuration"},
	{Name: "TagResource", Method: "POST", URI: "/resource-tags/{resourceId}"},
	{Name: "UntagResource", Method: "DELETE", URI: "/resource-tags/{resourceId}"},
	{Name: "UpdateMountTarget", Method: "PUT", URI: "/mount-targets/{mountTargetId}"},
}
