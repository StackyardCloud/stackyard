package server

// Amazon Bedrock Data Automation operations sourced from:
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_Operations_Data_Automation_for_Amazon_Bedrock.html
var bdaOperations = []bdaRESTOp{
	{Name: "CopyBlueprintStage", Method: "PUT", URI: "/blueprints/{blueprintArn}/copy-stage", Code: 200},
	{Name: "CreateBlueprint", Method: "PUT", URI: "/blueprints/", Code: 201},
	{Name: "CreateBlueprintVersion", Method: "POST", URI: "/blueprints/{blueprintArn}/versions/", Code: 201},
	{Name: "CreateDataAutomationLibrary", Method: "PUT", URI: "/data-automation-libraries/", Code: 201},
	{Name: "CreateDataAutomationProject", Method: "PUT", URI: "/data-automation-projects/", Code: 201},
	{Name: "DeleteBlueprint", Method: "DELETE", URI: "/blueprints/{blueprintArn}/", Code: 200},
	{Name: "DeleteDataAutomationLibrary", Method: "DELETE", URI: "/data-automation-libraries/{libraryArn}/", Code: 200},
	{Name: "DeleteDataAutomationProject", Method: "DELETE", URI: "/data-automation-projects/{projectArn}/", Code: 200},
	{Name: "GetBlueprint", Method: "POST", URI: "/blueprints/{blueprintArn}/", Code: 200},
	{Name: "GetBlueprintOptimizationStatus", Method: "POST", URI: "/getBlueprintOptimizationStatus/{invocationArn}", Code: 200},
	{Name: "GetDataAutomationLibrary", Method: "POST", URI: "/data-automation-libraries/{libraryArn}/", Code: 200},
	{Name: "GetDataAutomationLibraryEntity", Method: "POST", URI: "/data-automation-libraries/{libraryArn}/entityType/{entityType}/entities/{entityId}", Code: 200},
	{Name: "GetDataAutomationLibraryIngestionJob", Method: "POST", URI: "/data-automation-libraries/{libraryArn}/library-ingestion-jobs/{jobArn}", Code: 200},
	{Name: "GetDataAutomationProject", Method: "POST", URI: "/data-automation-projects/{projectArn}/", Code: 200},
	{Name: "InvokeBlueprintOptimizationAsync", Method: "POST", URI: "/invokeBlueprintOptimizationAsync", Code: 200},
	{Name: "InvokeDataAutomationLibraryIngestionJob", Method: "PUT", URI: "/data-automation-libraries/{libraryArn}/library-ingestion-jobs/", Code: 201},
	{Name: "ListBlueprints", Method: "POST", URI: "/blueprints/", Code: 200},
	{Name: "ListDataAutomationLibraries", Method: "POST", URI: "/data-automation-libraries/", Code: 200},
	{Name: "ListDataAutomationLibraryEntities", Method: "POST", URI: "/data-automation-libraries/{libraryArn}/entityType/{entityType}/entities/", Code: 200},
	{Name: "ListDataAutomationLibraryIngestionJobs", Method: "POST", URI: "/data-automation-libraries/{libraryArn}/library-ingestion-jobs/", Code: 200},
	{Name: "ListDataAutomationProjects", Method: "POST", URI: "/data-automation-projects/", Code: 200},
	{Name: "ListTagsForResource", Method: "POST", URI: "/listTagsForResource", Code: 200},
	{Name: "TagResource", Method: "POST", URI: "/tagResource", Code: 200},
	{Name: "UntagResource", Method: "POST", URI: "/untagResource", Code: 200},
	{Name: "UpdateBlueprint", Method: "PUT", URI: "/blueprints/{blueprintArn}/", Code: 200},
	{Name: "UpdateDataAutomationLibrary", Method: "PUT", URI: "/data-automation-libraries/{libraryArn}/", Code: 200},
	{Name: "UpdateDataAutomationProject", Method: "PUT", URI: "/data-automation-projects/{projectArn}/", Code: 200},
}
