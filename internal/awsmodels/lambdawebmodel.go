package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py --wire-names .../lambda-web/2025-03-07/service-2.json internal/awsmodels/lambdaweb/model.json

//go:embed lambdaweb/model.json
var lambdaWebModelJSON []byte

var lambdaWebModel = sync.OnceValue(func() *Model { return mustLoadModel("lambdaweb", lambdaWebModelJSON) })

// LambdaWebModel returns the validation model for Lambda Web.
func LambdaWebModel() *Model { return lambdaWebModel() }
