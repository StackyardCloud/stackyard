package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../cloudwatchomni/2025-01-01/service-2.json internal/awsmodels/cloudwatchomni/model.json

//go:embed cloudwatchomni/model.json
var cloudwatchomniModelJSON []byte

var cloudwatchomniModel = sync.OnceValue(func() *Model { return mustLoadModel("cloudwatchomni", cloudwatchomniModelJSON) })

// CloudWatchOmniModel returns the validation model for CloudWatch Omni.
func CloudWatchOmniModel() *Model { return cloudwatchomniModel() }
