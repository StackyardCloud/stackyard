package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../pricing-plan-manager/2025-08-05/service-2.json internal/awsmodels/pricingplanmanager/model.json

//go:embed pricingplanmanager/model.json
var pricingplanmanagerModelJSON []byte

var pricingplanmanagerModel = sync.OnceValue(func() *Model { return mustLoadModel("pricingplanmanager", pricingplanmanagerModelJSON) })

// PricingPlanManagerModel returns the validation model for AWS Pricing Plan Manager.
func PricingPlanManagerModel() *Model { return pricingplanmanagerModel() }
