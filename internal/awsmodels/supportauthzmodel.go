package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../supportauthz/2026-06-30/service-2.json internal/awsmodels/supportauthz/model.json

//go:embed supportauthz/model.json
var supportauthzModelJSON []byte

var supportauthzModel = sync.OnceValue(func() *Model { return mustLoadModel("supportauthz", supportauthzModelJSON) })

// SupportAuthZModel returns the validation model for AWS SupportAuthZ.
func SupportAuthZModel() *Model { return supportauthzModel() }
