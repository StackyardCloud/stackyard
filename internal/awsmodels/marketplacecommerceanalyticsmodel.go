package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../marketplacecommerceanalytics/2015-07-01/service-2.json internal/awsmodels/marketplacecommerceanalytics/model.json

//go:embed marketplacecommerceanalytics/model.json
var marketplaceCommerceAnalyticsModelJSON []byte

var marketplaceCommerceAnalyticsModel = sync.OnceValue(func() *Model {
	return mustLoadModel("marketplacecommerceanalytics", marketplaceCommerceAnalyticsModelJSON)
})

// MarketplaceCommerceAnalyticsModel returns the validation model for AWS Marketplace Commerce Analytics.
func MarketplaceCommerceAnalyticsModel() *Model { return marketplaceCommerceAnalyticsModel() }
