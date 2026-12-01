package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../route53globalresolver/2022-09-27/service-2.json internal/awsmodels/route53globalresolver/model.json

//go:embed route53globalresolver/model.json
var route53GlobalResolverModelJSON []byte

var route53GlobalResolverModel = sync.OnceValue(func() *Model {
	return mustLoadModel("route53globalresolver", route53GlobalResolverModelJSON)
})

// Route53GlobalResolverModel returns the validation model for Route 53 Global Resolver.
func Route53GlobalResolverModel() *Model { return route53GlobalResolverModel() }
