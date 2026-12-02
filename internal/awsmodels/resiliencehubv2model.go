package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../resiliencehubv2/2026-02-17/service-2.json internal/awsmodels/resiliencehubv2/model.json

//go:embed resiliencehubv2/model.json
var resiliencehubv2ModelJSON []byte

var resiliencehubv2Model = sync.OnceValue(func() *Model { return mustLoadModel("resiliencehubv2", resiliencehubv2ModelJSON) })

// ResilienceHubV2Model returns the validation model for Resilience Hub V2.
func ResilienceHubV2Model() *Model { return resiliencehubv2Model() }
