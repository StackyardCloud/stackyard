package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../partnercentral-channel/2024-03-18/service-2.json internal/awsmodels/partnercentralchannel/model.json

//go:embed partnercentralchannel/model.json
var partnerCentralChannelModelJSON []byte

var partnerCentralChannelModel = sync.OnceValue(func() *Model { return mustLoadModel("partnercentralchannel", partnerCentralChannelModelJSON) })

// PartnerCentralChannelModel returns the validation model for AWS Partner Central Channel.
func PartnerCentralChannelModel() *Model { return partnerCentralChannelModel() }
