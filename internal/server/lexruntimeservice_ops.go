package server

// Amazon Lex Runtime Service (V1) operations, from the AWS CLI 2.42.1 model
// (botocore/data/lex-runtime/2016-11-28/service-2.json), mirrored at
// https://github.com/aws/aws-cli/blob/v2/awscli/botocore/data/lex-runtime/2016-11-28/service-2.json
var lexr1Operations = []lexm1Op{
	{Name: "DeleteSession", Method: "DELETE", URI: "/bot/{botName}/alias/{botAlias}/user/{userId}/session", Status: 200},
	{Name: "GetSession", Method: "GET", URI: "/bot/{botName}/alias/{botAlias}/user/{userId}/session/", Status: 200},
	{Name: "PostContent", Method: "POST", URI: "/bot/{botName}/alias/{botAlias}/user/{userId}/content", Status: 200},
	{Name: "PostText", Method: "POST", URI: "/bot/{botName}/alias/{botAlias}/user/{userId}/text", Status: 200},
	{Name: "PutSession", Method: "POST", URI: "/bot/{botName}/alias/{botAlias}/user/{userId}/session", Status: 200},
}
