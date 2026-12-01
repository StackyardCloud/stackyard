package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../s3files/2025-05-05/service-2.json internal/awsmodels/s3files/model.json

//go:embed s3files/model.json
var s3FilesModelJSON []byte

var s3FilesModel = sync.OnceValue(func() *Model { return mustLoadModel("s3files", s3FilesModelJSON) })

// S3FilesModel returns the validation model for Amazon S3 Files.
func S3FilesModel() *Model { return s3FilesModel() }
