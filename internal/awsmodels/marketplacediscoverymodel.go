package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../marketplace-discovery/2026-02-05/service-2.json internal/awsmodels/marketplacediscovery/model.json

//go:embed marketplacediscovery/model.json
var marketplaceDiscoveryModelJSON []byte

var marketplaceDiscoveryModel = sync.OnceValue(func() *Model { return mustLoadModel("marketplacediscovery", marketplaceDiscoveryModelJSON) })

// MarketplaceDiscoveryModel returns the validation model for AWS Marketplace Discovery.
func MarketplaceDiscoveryModel() *Model { return marketplaceDiscoveryModel() }
