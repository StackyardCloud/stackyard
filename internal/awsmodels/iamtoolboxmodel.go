package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../iam-toolbox/2018-05-10/service-2.json internal/awsmodels/iamtoolbox/model.json

//go:embed iamtoolbox/model.json
var iamtoolboxModelJSON []byte

var iamtoolboxModel = sync.OnceValue(func() *Model { return mustLoadModel("iamtoolbox", iamtoolboxModelJSON) })

// IAMToolboxModel returns the validation model for IAM Toolbox.
func IAMToolboxModel() *Model { return iamtoolboxModel() }
