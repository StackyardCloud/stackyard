package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../marketplace-entitlement/2017-01-11/service-2.json internal/awsmodels/marketplaceentitlementservice/model.json

//go:embed marketplaceentitlementservice/model.json
var marketplaceEntitlementServiceModelJSON []byte

var marketplaceEntitlementServiceModel = sync.OnceValue(func() *Model {
	return mustLoadModel("marketplaceentitlementservice", marketplaceEntitlementServiceModelJSON)
})

// MarketplaceEntitlementServiceModel returns the validation model for AWS Marketplace Entitlement Service.
func MarketplaceEntitlementServiceModel() *Model { return marketplaceEntitlementServiceModel() }
