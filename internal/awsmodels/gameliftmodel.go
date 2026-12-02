package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../gamelift/2015-10-01/service-2.json internal/awsmodels/gamelift/model.json

//go:embed gamelift/model.json
var gameliftModelJSON []byte

var gameliftModel = sync.OnceValue(func() *Model { return mustLoadModel("gamelift", gameliftModelJSON) })

// GameLiftModel returns the validation model for GameLift.
func GameLiftModel() *Model { return gameliftModel() }
