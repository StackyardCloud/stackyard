package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../backupsearch/2018-05-10/service-2.json internal/awsmodels/backupsearch/model.json

//go:embed backupsearch/model.json
var backupSearchModelJSON []byte

var backupSearchModel = sync.OnceValue(func() *Model { return mustLoadModel("backupsearch", backupSearchModelJSON) })

// BackupSearchModel returns the validation model for AWS Backup Search.
func BackupSearchModel() *Model { return backupSearchModel() }
