package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../voice-id/2021-09-27/service-2.json internal/awsmodels/voiceid/model.json

//go:embed voiceid/model.json
var voiceIDModelJSON []byte

var voiceIDModel = sync.OnceValue(func() *Model { return mustLoadModel("voiceid", voiceIDModelJSON) })

// VoiceIDModel returns the validation model for Amazon Voice ID.
func VoiceIDModel() *Model { return voiceIDModel() }
