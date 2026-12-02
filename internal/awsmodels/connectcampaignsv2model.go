package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../connectcampaignsv2/2024-04-23/service-2.json internal/awsmodels/connectcampaignsv2/model.json

//go:embed connectcampaignsv2/model.json
var connectCampaignsV2ModelJSON []byte

var connectCampaignsV2Model = sync.OnceValue(func() *Model { return mustLoadModel("connectcampaignsv2", connectCampaignsV2ModelJSON) })

// ConnectCampaignsV2Model returns the validation model for Amazon Connect Outbound Campaigns V2.
func ConnectCampaignsV2Model() *Model { return connectCampaignsV2Model() }
