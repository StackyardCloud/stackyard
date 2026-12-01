package server

// Amazon AppIntegrations operations sourced from:
// https://docs.aws.amazon.com/connect/latest/APIReference/API_Operations_Amazon_AppIntegrations_Service.html
var appIntegrationsOperations = []ccmpRESTOp{
	{Name: "CreateApplication", Method: "POST", URI: "/applications"},
	{Name: "CreateDataIntegration", Method: "POST", URI: "/dataIntegrations"},
	{Name: "CreateDataIntegrationAssociation", Method: "POST", URI: "/dataIntegrations/{Identifier}/associations"},
	{Name: "CreateEventIntegration", Method: "POST", URI: "/eventIntegrations"},
	{Name: "DeleteApplication", Method: "DELETE", URI: "/applications/{ApplicationIdentifier}"},
	{Name: "DeleteDataIntegration", Method: "DELETE", URI: "/dataIntegrations/{Identifier}"},
	{Name: "DeleteEventIntegration", Method: "DELETE", URI: "/eventIntegrations/{Name}"},
	{Name: "GetApplication", Method: "GET", URI: "/applications/{ApplicationIdentifier}"},
	{Name: "GetDataIntegration", Method: "GET", URI: "/dataIntegrations/{Identifier}"},
	{Name: "GetEventIntegration", Method: "GET", URI: "/eventIntegrations/{Name}"},
	{Name: "ListApplicationAssociations", Method: "GET", URI: "/applications/{ApplicationIdentifier}/associations"},
	{Name: "ListApplications", Method: "GET", URI: "/applications"},
	{Name: "ListDataIntegrationAssociations", Method: "GET", URI: "/dataIntegrations/{Identifier}/associations"},
	{Name: "ListDataIntegrations", Method: "GET", URI: "/dataIntegrations"},
	{Name: "ListEventIntegrationAssociations", Method: "GET", URI: "/eventIntegrations/{Name}/associations"},
	{Name: "ListEventIntegrations", Method: "GET", URI: "/eventIntegrations"},
	{Name: "ListTagsForResource", Method: "GET", URI: "/tags/{resourceArn}"},
	{Name: "TagResource", Method: "POST", URI: "/tags/{resourceArn}"},
	{Name: "UntagResource", Method: "DELETE", URI: "/tags/{resourceArn}"},
	{Name: "UpdateApplication", Method: "PATCH", URI: "/applications/{ApplicationIdentifier}"},
	{Name: "UpdateDataIntegration", Method: "PATCH", URI: "/dataIntegrations/{Identifier}"},
	{Name: "UpdateDataIntegrationAssociation", Method: "PATCH", URI: "/dataIntegrations/{Identifier}/associations/{DataIntegrationAssociationIdentifier}"},
	{Name: "UpdateEventIntegration", Method: "PATCH", URI: "/eventIntegrations/{Name}"},
}
