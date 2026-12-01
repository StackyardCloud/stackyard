package server

// AWS Backup Search operations, from the AWS CLI 2.42.1 model
// (botocore/data/backupsearch/2018-05-10/service-2.json).
var bksOperations = []slrOp{
	{Name: "GetSearchJob", Method: "GET", URI: "/search-jobs/{SearchJobIdentifier}"},
	{Name: "GetSearchResultExportJob", Method: "GET", URI: "/export-search-jobs/{ExportJobIdentifier}"},
	{Name: "ListSearchJobBackups", Method: "GET", URI: "/search-jobs/{SearchJobIdentifier}/backups"},
	{Name: "ListSearchJobResults", Method: "GET", URI: "/search-jobs/{SearchJobIdentifier}/search-results"},
	{Name: "ListSearchJobs", Method: "GET", URI: "/search-jobs"},
	{Name: "ListSearchResultExportJobs", Method: "GET", URI: "/export-search-jobs"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{ResourceArn}"},
	{Name: "StartSearchJob", Method: "PUT", URI: "/search-jobs"},
	{Name: "StartSearchResultExportJob", Method: "PUT", URI: "/export-search-jobs"},
	{Name: "StopSearchJob", Method: "PUT", URI: "/search-jobs/{SearchJobIdentifier}/actions/cancel"},
	{Name: "TagResource", Method: "POST", URI: "/tags/{ResourceArn}"},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{ResourceArn}"},
}
