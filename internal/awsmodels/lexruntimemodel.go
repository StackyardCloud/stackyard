package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../lex-runtime/2016-11-28/service-2.json internal/awsmodels/lexruntime/model.json

//go:embed lexruntime/model.json
var lexRuntimeModelJSON []byte

var lexRuntimeModel = sync.OnceValue(func() *Model { return mustLoadModel("lexruntime", lexRuntimeModelJSON) })

// LexRuntimeModel returns the validation model for Amazon Lex Runtime Service (V1).
func LexRuntimeModel() *Model { return lexRuntimeModel() }
