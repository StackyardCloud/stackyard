package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py --wire-names .../medialive/2017-10-14/service-2.json internal/awsmodels/medialive/model.json

//go:embed medialive/model.json
var mediaLiveModelJSON []byte

var mediaLiveModel = sync.OnceValue(func() *Model { return mustLoadModel("medialive", mediaLiveModelJSON) })

// MediaLiveModel returns the validation model for AWS Elemental MediaLive.
func MediaLiveModel() *Model { return mediaLiveModel() }
