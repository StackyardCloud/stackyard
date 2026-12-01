package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../devops-agent/2026-01-01/service-2.json internal/awsmodels/devopsagent/model.json

//go:embed devopsagent/model.json
var devOpsAgentModelJSON []byte

var devOpsAgentModel = sync.OnceValue(func() *Model { return mustLoadModel("devopsagent", devOpsAgentModelJSON) })

// DevOpsAgentModel returns the validation model for AWS DevOps Agent.
func DevOpsAgentModel() *Model { return devOpsAgentModel() }
