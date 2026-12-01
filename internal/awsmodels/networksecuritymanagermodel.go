package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../network-security-manager/2025-10-30/service-2.json internal/awsmodels/networksecuritymanager/model.json

//go:embed networksecuritymanager/model.json
var networkSecurityManagerModelJSON []byte

var networkSecurityManagerModel = sync.OnceValue(func() *Model {
	return mustLoadModel("networksecuritymanager", networkSecurityManagerModelJSON)
})

// NetworkSecurityManagerModel returns the validation model for AWS Network Security Manager.
func NetworkSecurityManagerModel() *Model { return networkSecurityManagerModel() }
