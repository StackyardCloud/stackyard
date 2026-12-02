package server

// Amazon WorkMail Message Flow operations, from the AWS CLI 2.42.1 model
// (botocore/data/workmailmessageflow/2019-05-01/service-2.json); API reference:
// https://docs.aws.amazon.com/workmail/latest/APIReference/API_Operations_Amazon_WorkMail_Message_Flow.html
var wmmfOperations = []rjdOp{
	{Name: "GetRawMessageContent", Method: "GET", URI: "/messages/{messageId}"},
	{Name: "PutRawMessageContent", Method: "POST", URI: "/messages/{messageId}"},
}
