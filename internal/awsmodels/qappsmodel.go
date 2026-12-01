package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../qapps/2023-11-27/service-2.json internal/awsmodels/qapps/model.json

//go:embed qapps/model.json
var qappsModelJSON []byte

var qappsModel = sync.OnceValue(func() *Model { return mustLoadModel("qapps", qappsModelJSON) })

// QAppsModel returns the validation model for Amazon Q Apps.
func QAppsModel() *Model { return qappsModel() }
