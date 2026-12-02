package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../sagemakertrainingsessionruntime/2025-02-10/service-2.json internal/awsmodels/sagemakertrainingsessionruntime/model.json

//go:embed sagemakertrainingsessionruntime/model.json
var smtsrModelJSON []byte

var smtsrModel = sync.OnceValue(func() *Model { return mustLoadModel("sagemakertrainingsessionruntime", smtsrModelJSON) })

// SageMakerTrainingSessionRuntimeModel returns the validation model for SageMaker Training Session Runtime.
func SageMakerTrainingSessionRuntimeModel() *Model { return smtsrModel() }
