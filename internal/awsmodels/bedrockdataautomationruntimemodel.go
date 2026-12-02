package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../bedrock-data-automation-runtime/2024-06-13/service-2.json internal/awsmodels/bedrockdataautomationruntime/model.json

//go:embed bedrockdataautomationruntime/model.json
var bdarModelJSON []byte

var bdarModel = sync.OnceValue(func() *Model { return mustLoadModel("bedrockdataautomationruntime", bdarModelJSON) })

// BedrockDataAutomationRuntimeModel returns the validation model for Amazon Bedrock Data Automation Runtime.
func BedrockDataAutomationRuntimeModel() *Model { return bdarModel() }
