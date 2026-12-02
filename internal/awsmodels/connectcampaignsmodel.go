package awsmodels

import (
	_ "embed"
	"sync"
)

// Slim copy of the AWS CLI 2.42.1 model, written by scripts/gen-aws-model-slim.py:
//   gen-aws-model-slim.py .../connectcampaigns/2021-01-30/service-2.json internal/awsmodels/connectcampaigns/model.json

//go:embed connectcampaigns/model.json
var connectCampaignsModelJSON []byte

var connectCampaignsModel = sync.OnceValue(func() *Model { return mustLoadModel("connectcampaigns", connectCampaignsModelJSON) })

// ConnectCampaignsModel returns the validation model for Amazon Connect Outbound Campaigns.
func ConnectCampaignsModel() *Model { return connectCampaignsModel() }
