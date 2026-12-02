package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../sustainability/2018-05-10/service-2.json internal/awsmodels/sustainability/model.json

//go:embed sustainability/model.json
var sustainabilityModelJSON []byte

var sustainabilityModel = sync.OnceValue(func() *Model { return mustLoadModel("sustainability", sustainabilityModelJSON) })

// SustainabilityModel returns the validation model for AWS Sustainability.
func SustainabilityModel() *Model { return sustainabilityModel() }
