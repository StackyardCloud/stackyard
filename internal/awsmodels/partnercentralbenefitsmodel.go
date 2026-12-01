package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../partnercentral-benefits/2018-05-10/service-2.json internal/awsmodels/partnercentralbenefits/model.json

//go:embed partnercentralbenefits/model.json
var partnerCentralBenefitsModelJSON []byte

var partnerCentralBenefitsModel = sync.OnceValue(func() *Model { return mustLoadModel("partnercentralbenefits", partnerCentralBenefitsModelJSON) })

// PartnerCentralBenefitsModel returns the validation model for AWS Partner Central Benefits.
func PartnerCentralBenefitsModel() *Model { return partnerCentralBenefitsModel() }
