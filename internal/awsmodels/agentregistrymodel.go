package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../agent-registry/2025-12-01/service-2.json internal/awsmodels/agentregistry/model.json

//go:embed agentregistry/model.json
var agentRegistryModelJSON []byte

var agentRegistryModel = sync.OnceValue(func() *Model { return mustLoadModel("agentregistry", agentRegistryModelJSON) })

// AgentRegistryModel returns the validation model for the AWS Agent Registry data plane.
func AgentRegistryModel() *Model { return agentRegistryModel() }
