package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py --wire-names .../greengrass/2017-06-07/service-2.json internal/awsmodels/greengrass/model.json

//go:embed greengrass/model.json
var greengrassModelJSON []byte

var greengrassModel = sync.OnceValue(func() *Model { return mustLoadModel("greengrass", greengrassModelJSON) })

// GreengrassModel returns the validation model for AWS IoT Greengrass V1.
func GreengrassModel() *Model { return greengrassModel() }
