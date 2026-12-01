package server

// Amazon Voice ID operations, from the AWS CLI 2.42.1 model
// (botocore/data/voice-id/2021-09-27/service-2.json), mirrored at
// https://github.com/aws/aws-cli/blob/v2/awscli/botocore/data/voice-id/2021-09-27/service-2.json
// API reference: https://docs.aws.amazon.com/voiceid/latest/APIReference/API_Operations.html
var vidOperations = []vidOp{
	{Name: "AssociateFraudster"},
	{Name: "CreateDomain"},
	{Name: "CreateWatchlist"},
	{Name: "DeleteDomain"},
	{Name: "DeleteFraudster"},
	{Name: "DeleteSpeaker"},
	{Name: "DeleteWatchlist"},
	{Name: "DescribeDomain"},
	{Name: "DescribeFraudster"},
	{Name: "DescribeFraudsterRegistrationJob"},
	{Name: "DescribeSpeaker"},
	{Name: "DescribeSpeakerEnrollmentJob"},
	{Name: "DescribeWatchlist"},
	{Name: "DisassociateFraudster"},
	{Name: "EvaluateSession"},
	{Name: "ListDomains"},
	{Name: "ListFraudsterRegistrationJobs"},
	{Name: "ListFraudsters"},
	{Name: "ListSpeakerEnrollmentJobs"},
	{Name: "ListSpeakers"},
	{Name: "ListTagsForResource"},
	{Name: "ListWatchlists"},
	{Name: "OptOutSpeaker"},
	{Name: "StartFraudsterRegistrationJob"},
	{Name: "StartSpeakerEnrollmentJob"},
	{Name: "TagResource"},
	{Name: "UntagResource"},
	{Name: "UpdateDomain"},
	{Name: "UpdateWatchlist"},
}
