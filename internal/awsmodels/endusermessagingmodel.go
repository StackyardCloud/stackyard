package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../endusermessaging/2026-09-21/service-2.json internal/awsmodels/endusermessaging/model.json

//go:embed endusermessaging/model.json
var endUserMessagingModelJSON []byte

var endUserMessagingModel = sync.OnceValue(func() *Model { return mustLoadModel("endusermessaging", endUserMessagingModelJSON) })

// EndUserMessagingModel returns the validation model for AWS End User Messaging.
func EndUserMessagingModel() *Model { return endUserMessagingModel() }
