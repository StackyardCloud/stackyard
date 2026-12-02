package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../compute-optimizer-automation/2025-09-22/service-2.json internal/awsmodels/computeoptimizerautomation/model.json

//go:embed computeoptimizerautomation/model.json
var computeoptimizerautomationModelJSON []byte

var computeoptimizerautomationModel = sync.OnceValue(func() *Model { return mustLoadModel("computeoptimizerautomation", computeoptimizerautomationModelJSON) })

// ComputeOptimizerAutomationModel returns the validation model for ComputeOptimizerAutomation.
func ComputeOptimizerAutomationModel() *Model { return computeoptimizerautomationModel() }
