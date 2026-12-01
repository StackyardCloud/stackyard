package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../lambda-microvms/2025-09-09/service-2.json internal/awsmodels/lambdamicrovms/model.json

//go:embed lambdamicrovms/model.json
var lambdaMicrovmsModelJSON []byte

var lambdaMicrovmsModel = sync.OnceValue(func() *Model { return mustLoadModel("lambdamicrovms", lambdaMicrovmsModelJSON) })

// LambdaMicrovmsModel returns the validation model for Lambda MicroVMs.
func LambdaMicrovmsModel() *Model { return lambdaMicrovmsModel() }
