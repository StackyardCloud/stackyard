package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../pricing/2017-10-15/service-2.json internal/awsmodels/pricing/model.json

//go:embed pricing/model.json
var pricingModelJSON []byte

var pricingModel = sync.OnceValue(func() *Model { return mustLoadModel("pricing", pricingModelJSON) })

// PricingModel returns the validation model for the AWS Price List Service.
func PricingModel() *Model { return pricingModel() }
