package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../uxc/2024-07-01/service-2.json internal/awsmodels/uxc/model.json

//go:embed uxc/model.json
var uXCModelJSON []byte

var uXCModel = sync.OnceValue(func() *Model { return mustLoadModel("uxc", uXCModelJSON) })

// UXCModel returns the validation model for AWS User Experience Customization.
func UXCModel() *Model { return uXCModel() }
