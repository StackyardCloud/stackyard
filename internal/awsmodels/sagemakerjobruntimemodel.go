package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../sagemakerjobruntime/2026-02-01/service-2.json internal/awsmodels/sagemakerjobruntime/model.json

//go:embed sagemakerjobruntime/model.json
var smjrModelJSON []byte

var smjrModel = sync.OnceValue(func() *Model { return mustLoadModel("sagemakerjobruntime", smjrModelJSON) })

// SageMakerJobRuntimeModel returns the validation model for the SageMaker Job Runtime service.
func SageMakerJobRuntimeModel() *Model { return smjrModel() }
