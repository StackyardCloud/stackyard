package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../lambda-core/2026-04-30/service-2.json internal/awsmodels/lambdacore/model.json

//go:embed lambdacore/model.json
var lambdaCoreModelJSON []byte

var lambdaCoreModel = sync.OnceValue(func() *Model { return mustLoadModel("lambdacore", lambdaCoreModelJSON) })

// LambdaCoreModel returns the validation model for AWS Lambda Core.
func LambdaCoreModel() *Model { return lambdaCoreModel() }
