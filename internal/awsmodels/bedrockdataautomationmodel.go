package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../bedrock-data-automation/2023-07-26/service-2.json internal/awsmodels/bedrockdataautomation/model.json

//go:embed bedrockdataautomation/model.json
var bdaModelJSON []byte

var bdaModel = sync.OnceValue(func() *Model { return mustLoadModel("bedrockdataautomation", bdaModelJSON) })

// BedrockDataAutomationModel returns the validation model for Amazon Bedrock Data Automation.
func BedrockDataAutomationModel() *Model { return bdaModel() }
