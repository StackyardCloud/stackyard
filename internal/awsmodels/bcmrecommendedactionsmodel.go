package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../bcm-recommended-actions/2024-11-14/service-2.json internal/awsmodels/bcmrecommendedactions/model.json

//go:embed bcmrecommendedactions/model.json
var bcmrecommendedactionsModelJSON []byte

var bcmrecommendedactionsModel = sync.OnceValue(func() *Model { return mustLoadModel("bcmrecommendedactions", bcmrecommendedactionsModelJSON) })

// BCMRecommendedActionsModel returns the validation model for AWS Billing and Cost Management Recommended Actions.
func BCMRecommendedActionsModel() *Model { return bcmrecommendedactionsModel() }
