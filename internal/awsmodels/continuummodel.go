package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py --wire-names .../continuum/2022-07-26/service-2.json internal/awsmodels/continuum/model.json

//go:embed continuum/model.json
var continuumModelJSON []byte

var continuumModel = sync.OnceValue(func() *Model { return mustLoadModel("continuum", continuumModelJSON) })

// ContinuumModel returns the validation model for AWS Continuum.
func ContinuumModel() *Model { return continuumModel() }
