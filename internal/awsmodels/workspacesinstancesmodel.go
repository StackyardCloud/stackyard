package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../workspaces-instances/2022-07-26/service-2.json internal/awsmodels/workspacesinstances/model.json

//go:embed workspacesinstances/model.json
var workspacesinstancesModelJSON []byte

var workspacesinstancesModel = sync.OnceValue(func() *Model { return mustLoadModel("workspacesinstances", workspacesinstancesModelJSON) })

// WorkspacesInstancesModel returns the validation model for WorkspacesInstances.
func WorkspacesInstancesModel() *Model { return workspacesinstancesModel() }
