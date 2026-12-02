package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../signer-data/2017-08-25/service-2.json internal/awsmodels/signerdata/model.json

//go:embed signerdata/model.json
var signerdataModelJSON []byte

var signerdataModel = sync.OnceValue(func() *Model { return mustLoadModel("signerdata", signerdataModelJSON) })

// SignerDataModel returns the validation model for AWS Signer Data Plane.
func SignerDataModel() *Model { return signerdataModel() }
