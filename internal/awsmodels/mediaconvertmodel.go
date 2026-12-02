package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py --wire-names .../mediaconvert/2017-08-29/service-2.json internal/awsmodels/mediaconvert/model.json

//go:embed mediaconvert/model.json
var mcvModelJSON []byte

var mcvModel = sync.OnceValue(func() *Model { return mustLoadModel("mediaconvert", mcvModelJSON) })

// MediaConvertModel returns the validation model for AWS Elemental MediaConvert.
func MediaConvertModel() *Model { return mcvModel() }
