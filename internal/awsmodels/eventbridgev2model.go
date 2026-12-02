package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../eventbridgev2/2025-05-15/service-2.json internal/awsmodels/eventbridgev2/model.json

//go:embed eventbridgev2/model.json
var eventbridgev2ModelJSON []byte

var eventbridgev2Model = sync.OnceValue(func() *Model { return mustLoadModel("eventbridgev2", eventbridgev2ModelJSON) })

// EventBridgeV2Model returns the validation model for EventBridge V2.
func EventBridgeV2Model() *Model { return eventbridgev2Model() }
