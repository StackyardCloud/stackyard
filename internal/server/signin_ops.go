package server

// AWS Sign-In operations, from the AWS CLI 2.42.1 model
// (botocore/data/signin/2023-01-01/service-2.json): name, HTTP binding and
// success status. API reference:
// https://docs.aws.amazon.com/signin/latest/APIReference/API_Operations.html
// (the OAuth operations are documented as API_dataplane-signin_<Operation>.html)
var sginRoutes = []aaccRoute{
	{Name: "BatchRevokeSessions", Method: "POST", URI: "/batch-revoke-sessions", Status: 200},
	{Name: "CreateBearerToken", Method: "POST", URI: "/v1/token?x-amz-token-request-type=bearer", Status: 200},
	{Name: "CreateOAuth2Token", Method: "POST", URI: "/v1/token", Status: 200},
	{Name: "CreateOAuth2TokenWithIAM", Method: "POST", URI: "/v1/token?x-amz-client-auth-method=iam", Status: 200},
	{Name: "CreateOAuth2TokenWithTokenExchange", Method: "POST", URI: "/v1/token?x-amz-oauth-token-method=token-exchange", Status: 200},
	{Name: "DeleteConsoleAuthorizationConfiguration", Method: "POST", URI: "/delete-console-authorization-configuration", Status: 200},
	{Name: "DeleteResourcePermissionStatement", Method: "POST", URI: "/delete-resource-permission-statement", Status: 200},
	{Name: "GetConsoleAuthorizationConfiguration", Method: "POST", URI: "/get-console-authorization-configuration", Status: 200},
	{Name: "GetResourcePolicy", Method: "POST", URI: "/get-resource-policy", Status: 200},
	{Name: "GetSession", Method: "POST", URI: "/get-session", Status: 200},
	{Name: "IntrospectOAuth2TokenWithIAM", Method: "POST", URI: "/v1/introspect?x-amz-client-auth-method=iam", Status: 200},
	{Name: "ListResourcePermissionStatements", Method: "POST", URI: "/list-resource-permission-statements", Status: 200},
	{Name: "ListSessions", Method: "POST", URI: "/list-sessions", Status: 200},
	{Name: "PutConsoleAuthorizationConfiguration", Method: "POST", URI: "/put-console-authorization-configuration", Status: 200},
	{Name: "PutResourcePermissionStatement", Method: "POST", URI: "/put-resource-permission-statement", Status: 200},
	{Name: "RevokeOAuth2TokenWithIAM", Method: "POST", URI: "/v1/revoke?x-amz-client-auth-method=iam", Status: 200},
}
