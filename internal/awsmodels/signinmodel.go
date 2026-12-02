package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py --wire-names .../signin/2023-01-01/service-2.json internal/awsmodels/signin/model.json

//go:embed signin/model.json
var signinModelJSON []byte

var signinModel = sync.OnceValue(func() *Model { return mustLoadModel("signin", signinModelJSON) })

// SigninModel returns the validation model for AWS Sign-In.
func SigninModel() *Model { return signinModel() }
