package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../partnercentral-revenue-measurement/2022-07-26/service-2.json internal/awsmodels/partnercentralrevenuemeasurement/model.json

//go:embed partnercentralrevenuemeasurement/model.json
var partnerCentralRevenueMeasurementModelJSON []byte

var partnerCentralRevenueMeasurementModel = sync.OnceValue(func() *Model {
	return mustLoadModel("partnercentralrevenuemeasurement", partnerCentralRevenueMeasurementModelJSON)
})

// PartnerCentralRevenueMeasurementModel returns the validation model for AWS Partner Central Revenue Measurement.
func PartnerCentralRevenueMeasurementModel() *Model { return partnerCentralRevenueMeasurementModel() }
