package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../wisdom/2020-10-19/service-2.json internal/awsmodels/wisdom/model.json

//go:embed wisdom/model.json
var wisdomModelJSON []byte

var wisdomModel = sync.OnceValue(func() *Model { return mustLoadModel("wisdom", wisdomModelJSON) })

// WisdomModel returns the validation model for Amazon Connect Wisdom.
func WisdomModel() *Model { return wisdomModel() }
