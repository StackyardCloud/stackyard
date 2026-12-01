package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../connecthealth/2025-01-29/service-2.json internal/awsmodels/connecthealth/model.json

//go:embed connecthealth/model.json
var connectHealthModelJSON []byte

var connectHealthModel = sync.OnceValue(func() *Model { return mustLoadModel("connecthealth", connectHealthModelJSON) })

// ConnectHealthModel returns the validation model for Amazon Connect Health.
func ConnectHealthModel() *Model { return connectHealthModel() }
