package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../interconnect/2022-07-26/service-2.json internal/awsmodels/interconnect/model.json

//go:embed interconnect/model.json
var interconnectModelJSON []byte

var interconnectModel = sync.OnceValue(func() *Model { return mustLoadModel("interconnect", interconnectModelJSON) })

// InterconnectModel returns the validation model for Interconnect.
func InterconnectModel() *Model { return interconnectModel() }
