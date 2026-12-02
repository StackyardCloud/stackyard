package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../account-access-runtime/2018-05-10/service-2.json internal/awsmodels/accountaccessruntime/model.json

//go:embed accountaccessruntime/model.json
var accountaccessruntimeModelJSON []byte

var accountaccessruntimeModel = sync.OnceValue(func() *Model { return mustLoadModel("accountaccessruntime", accountaccessruntimeModelJSON) })

// AccountAccessRuntimeModel returns the validation model for AWS Account Access Runtime.
func AccountAccessRuntimeModel() *Model { return accountaccessruntimeModel() }
