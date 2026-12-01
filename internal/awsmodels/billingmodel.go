package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../billing/2023-09-07/service-2.json internal/awsmodels/billing/model.json

//go:embed billing/model.json
var billingModelJSON []byte

var billingModel = sync.OnceValue(func() *Model { return mustLoadModel("billing", billingModelJSON) })

// BillingModel returns the validation model for AWS Billing.
func BillingModel() *Model { return billingModel() }
