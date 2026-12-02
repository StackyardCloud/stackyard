package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../workmailmessageflow/2019-05-01/service-2.json internal/awsmodels/workmailmessageflow/model.json

//go:embed workmailmessageflow/model.json
var workMailMessageFlowModelJSON []byte

var workMailMessageFlowModel = sync.OnceValue(func() *Model { return mustLoadModel("workmailmessageflow", workMailMessageFlowModelJSON) })

// WorkMailMessageFlowModel returns the validation model for Amazon WorkMail Message Flow.
func WorkMailMessageFlowModel() *Model { return workMailMessageFlowModel() }
