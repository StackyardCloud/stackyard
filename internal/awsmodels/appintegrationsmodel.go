package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../appintegrations/2020-07-29/service-2.json internal/awsmodels/appintegrations/model.json

//go:embed appintegrations/model.json
var appIntegrationsModelJSON []byte

var appIntegrationsModel = sync.OnceValue(func() *Model { return mustLoadModel("appintegrations", appIntegrationsModelJSON) })

// AppIntegrationsModel returns the validation model for Amazon AppIntegrations.
func AppIntegrationsModel() *Model { return appIntegrationsModel() }
