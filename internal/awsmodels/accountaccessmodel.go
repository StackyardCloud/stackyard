package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../account-access/2018-05-10/service-2.json internal/awsmodels/accountaccess/model.json

//go:embed accountaccess/model.json
var accountaccessModelJSON []byte

var accountaccessModel = sync.OnceValue(func() *Model { return mustLoadModel("accountaccess", accountaccessModelJSON) })

// AccountAccessModel returns the validation model for AWS Account Access.
func AccountAccessModel() *Model { return accountaccessModel() }
