package server

// SageMaker Job Runtime operations sourced from the AWS CLI 2.42.1 model and:
// https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_job_runtime_Sample.html
// https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_job_runtime_UpdateReward.html
var smjrOperations = []bdaRESTOp{
	{Name: "CompleteRollout", Method: "POST", URI: "/complete-rollout", Code: 200},
	{Name: "Sample", Method: "POST", URI: "/sample", Code: 200},
	{Name: "SampleWithResponseStream", Method: "POST", URI: "/sample-with-response-stream", Code: 200},
	{Name: "UpdateReward", Method: "POST", URI: "/update-reward", Code: 200},
}
