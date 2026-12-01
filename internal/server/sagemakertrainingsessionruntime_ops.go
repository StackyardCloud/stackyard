package server

// SageMaker Training Session Runtime operations sourced from the AWS CLI 2.42.1 model and:
// https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_training_session_runtime_GetTrainingOperationResult.html
// https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_training_session_runtime_SampleTrainingSession.html
var smtsrOperations = []bdaRESTOp{
	{Name: "ExecuteSamplingOperation", Method: "POST", URI: "/v1/training-sessions/{trainingSessionName}/sampling-operations", Code: 200},
	{Name: "ExecuteTrainingOperation", Method: "POST", URI: "/v1/training-sessions/{trainingSessionName}/operations", Code: 200},
	{Name: "GetSamplingOperationResult", Method: "GET", URI: "/v1/training-sessions/{trainingSessionName}/sampling-operations/{operationId}", Code: 200},
	{Name: "GetTrainingOperationResult", Method: "GET", URI: "/v1/training-sessions/{trainingSessionName}/operations/{operationId}", Code: 200},
	{Name: "SampleTrainingSession", Method: "POST", URI: "/training-sessions/{trainingSessionName}/sample", Code: 200},
	{Name: "SampleTrainingSessionWithResponseStream", Method: "POST", URI: "/training-sessions/{trainingSessionName}/sample-with-response-stream", Code: 200},
}
