package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../simpledbv2/2025-09-26/service-2.json internal/awsmodels/simpledbv2/model.json

//go:embed simpledbv2/model.json
var simpleDBV2ModelJSON []byte

var simpleDBV2Model = sync.OnceValue(func() *Model { return mustLoadModel("simpledbv2", simpleDBV2ModelJSON) })

// SimpleDBV2Model returns the validation model for Amazon SimpleDB v2.
func SimpleDBV2Model() *Model { return simpleDBV2Model() }
