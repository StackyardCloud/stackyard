package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../cur/2017-01-06/service-2.json internal/awsmodels/costandusagereportservice/model.json

//go:embed costandusagereportservice/model.json
var costandusagereportserviceModelJSON []byte

var costandusagereportserviceModel = sync.OnceValue(func() *Model { return mustLoadModel("costandusagereportservice", costandusagereportserviceModelJSON) })

// CostAndUsageReportServiceModel returns the validation model for the AWS Cost and Usage Report Service.
func CostAndUsageReportServiceModel() *Model { return costandusagereportserviceModel() }
