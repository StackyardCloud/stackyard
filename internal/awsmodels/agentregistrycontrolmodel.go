package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../agent-registry-control/2025-12-01/service-2.json internal/awsmodels/agentregistrycontrol/model.json

//go:embed agentregistrycontrol/model.json
var agentRegistryControlModelJSON []byte

var agentRegistryControlModel = sync.OnceValue(func() *Model { return mustLoadModel("agentregistrycontrol", agentRegistryControlModelJSON) })

// AgentRegistryControlModel returns the validation model for the AWS Agent Registry control plane.
func AgentRegistryControlModel() *Model { return agentRegistryControlModel() }
