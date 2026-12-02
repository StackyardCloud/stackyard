package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../migrationhub-config/2019-06-30/service-2.json internal/awsmodels/migrationhubconfig/model.json

//go:embed migrationhubconfig/model.json
var migrationHubConfigModelJSON []byte

var migrationHubConfigModel = sync.OnceValue(func() *Model { return mustLoadModel("migrationhubconfig", migrationHubConfigModelJSON) })

// MigrationHubConfigModel returns the validation model for AWS Migration Hub Config.
func MigrationHubConfigModel() *Model { return migrationHubConfigModel() }
