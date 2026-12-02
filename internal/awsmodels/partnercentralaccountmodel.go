package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../partnercentral-account/2025-04-04/service-2.json internal/awsmodels/partnercentralaccount/model.json

//go:embed partnercentralaccount/model.json
var partnerCentralAccountModelJSON []byte

var partnerCentralAccountModel = sync.OnceValue(func() *Model { return mustLoadModel("partnercentralaccount", partnerCentralAccountModelJSON) })

// PartnerCentralAccountModel returns the validation model for AWS Partner Central Account.
func PartnerCentralAccountModel() *Model { return partnerCentralAccountModel() }
