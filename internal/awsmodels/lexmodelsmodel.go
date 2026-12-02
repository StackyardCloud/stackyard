package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../lex-models/2017-04-19/service-2.json internal/awsmodels/lexmodels/model.json

//go:embed lexmodels/model.json
var lexModelsModelJSON []byte

var lexModelsModel = sync.OnceValue(func() *Model { return mustLoadModel("lexmodels", lexModelsModelJSON) })

// LexModelsModel returns the validation model for Amazon Lex Model Building Service (V1).
func LexModelsModel() *Model { return lexModelsModel() }
