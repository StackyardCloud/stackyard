package server

// Amazon EventBridge V2 operations sourced from:
// https://docs.aws.amazon.com/eventbridgev2/latest/APIReference/API_Operations.html
var ebv2Operations = []cborOperation{
	{Name: "CreateEventBus"},
	{Name: "CreateEventSource"},
	{Name: "CreateSubscriber"},
	{Name: "DeleteEventBus"},
	{Name: "DeleteEventSource"},
	{Name: "DeleteResourcePolicy"},
	{Name: "DeleteSubscriber"},
	{Name: "DescribeEventBus"},
	{Name: "DescribeEventSource"},
	{Name: "DescribeSubscriber"},
	{Name: "GetResourcePolicy"},
	{Name: "ListEventBuses"},
	{Name: "ListEventSources"},
	{Name: "ListResourcePolicies"},
	{Name: "ListSubscribers"},
	{Name: "ListTagsForResource"},
	{Name: "PutEvents"},
	{Name: "PutRawEvents"},
	{Name: "PutResourcePolicy"},
	{Name: "RevokeResource"},
	{Name: "RotateWebhookCredentials"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateEventBus"},
	{Name: "UpdateEventSource"},
	{Name: "UpdateSubscriber"},
}
