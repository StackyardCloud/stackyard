// Command compute-optimizer-automation drives AWS Compute Optimizer
// Automation on Stackyard over the Smithy RPC v2 CBOR protocol: it enrolls the
// account, creates an unattached gp2 volume through the EC2 API, finds the
// recommended actions Compute Optimizer Automation derives for it, previews
// and creates an automation rule, upgrades the volume to gp3 with an
// automation event, checks the change in EC2, and rolls it back.
//
// The SDK has no Compute Optimizer Automation module in this repository's
// go.mod, so requests are encoded with smithy-go's CBOR package (what the
// SDK's rpc-v2-cbor clients use) and signed by hand; EC2 uses the SDK.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go/encoding/cbor"
)

const service, signingName = "ComputeOptimizerAutomationService", "aco-automation"

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
}

func newClient() client {
	return client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
}

func (c client) ec2() *ec2.Client {
	return ec2.NewFromConfig(aws.Config{Region: c.region, Credentials: c.creds}, func(o *ec2.Options) {
		o.BaseEndpoint = aws.String(c.endpoint)
	})
}

func main() {
	c := newClient()
	ctx := context.Background()
	fmt.Printf("Stackyard Compute Optimizer Automation client (rpc-v2-cbor) using %s\n", c.endpoint)
	enrolled := c.call("UpdateEnrollmentConfiguration", cbor.Map{"status": cbor.String("Active")})
	fmt.Printf("enrollment: %s\n", str(enrolled["status"]))

	created, err := c.ec2().CreateVolume(ctx, &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String("us-east-1a"), Size: aws.Int32(500), VolumeType: ec2types.VolumeTypeGp2,
	})
	if err != nil {
		exitf("CreateVolume: %v", err)
	}
	vol := aws.ToString(created.VolumeId)
	actions := c.call("ListRecommendedActions", cbor.Map{"filters": cbor.List{
		cbor.Map{"name": cbor.String("ResourceId"), "values": cbor.List{cbor.String(vol)}},
	}})["recommendedActions"].(cbor.List)
	var upgrade string
	for _, a := range actions {
		am := a.(cbor.Map)
		savings := am["estimatedMonthlySavings"].(cbor.Map)["beforeDiscountSavings"]
		fmt.Printf("recommended for %s: %s, saving $%v a month\n", vol, str(am["recommendedActionType"]), savings)
		if str(am["recommendedActionType"]) == "UpgradeEbsVolumeType" {
			upgrade = str(am["recommendedActionId"])
		}
	}

	ruleIn := cbor.Map{
		"ruleType": cbor.String("AccountRule"), "recommendedActionTypes": cbor.List{cbor.String("UpgradeEbsVolumeType")},
		"criteria": cbor.Map{"ebsVolumeSizeInGib": cbor.List{cbor.Map{
			"comparison": cbor.String("NumericGreaterThanEquals"), "values": cbor.List{cbor.Uint(100)},
		}}},
	}
	preview := c.call("ListAutomationRulePreview", ruleIn)["previewResults"].(cbor.List)
	fmt.Printf("a rule for gp2 volumes of 100 GiB or more would act on %d volume(s)\n", len(preview))
	ruleIn["name"] = cbor.String(fmt.Sprintf("upgrade-gp2-%d", time.Now().UnixNano()))
	ruleIn["status"] = cbor.String("Active")
	ruleIn["schedule"] = cbor.Map{"scheduleExpression": cbor.String("cron(0 3 ? * SUN *)"), "executionWindowInMinutes": cbor.Uint(120)}
	rule := c.call("CreateAutomationRule", ruleIn)
	fmt.Printf("rule %s created at revision %v\n", str(rule["ruleArn"]), rule["ruleRevision"])

	event := str(c.call("StartAutomationEvent", cbor.Map{"recommendedActionId": cbor.String(upgrade)})["eventId"])
	c.waitStatus(event, "Complete")
	fmt.Printf("volume %s is now %s\n", vol, c.volumeType(vol))

	c.call("RollbackAutomationEvent", cbor.Map{"eventId": cbor.String(event)})
	c.waitStatus(event, "RollbackComplete")
	fmt.Printf("volume %s is back to %s\n", vol, c.volumeType(vol))

	c.call("DeleteAutomationRule", cbor.Map{"ruleArn": rule["ruleArn"], "ruleRevision": rule["ruleRevision"]})
}

func (c client) volumeType(id string) string {
	out, err := c.ec2().DescribeVolumes(context.Background(), &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
	if err != nil || len(out.Volumes) != 1 {
		exitf("DescribeVolumes %s: %v", id, err)
	}
	return string(out.Volumes[0].VolumeType)
}

func (c client) waitStatus(event, want string) {
	for i := 0; i < 30; i++ {
		got := c.call("GetAutomationEvent", cbor.Map{"eventId": cbor.String(event)})
		if str(got["eventStatus"]) == want {
			fmt.Printf("event %s: %s\n", event, want)
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	exitf("event %s never reached %s", event, want)
}

// call sends one rpc-v2-cbor request and returns the decoded reply.
func (c client) call(op string, in cbor.Map) cbor.Map {
	body := cbor.Encode(in)
	req, err := http.NewRequest(http.MethodPost, c.endpoint+"/service/"+service+"/operation/"+op, bytes.NewReader(body))
	if err != nil {
		exitf("%s: %v", op, err)
	}
	req.Header.Set("Smithy-Protocol", "rpc-v2-cbor")
	req.Header.Set("Content-Type", "application/cbor")
	req.Header.Set("Accept", "application/cbor")
	creds, err := c.creds.Retrieve(context.Background())
	if err != nil {
		exitf("credentials: %v", err)
	}
	sum := sha256.Sum256(body)
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, req, hex.EncodeToString(sum[:]), signingName, c.region, time.Now()); err != nil {
		exitf("sign %s: %v", op, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	v, err := cbor.Decode(raw)
	out, ok := v.(cbor.Map)
	if err != nil || !ok || resp.Header.Get("Smithy-Protocol") != "rpc-v2-cbor" {
		exitf("%s: %d, not an rpc-v2-cbor reply (%v)", op, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		exitf("%s: %d %s: %s", op, resp.StatusCode, str(out["__type"]), str(out["message"]))
	}
	return out
}

func str(v cbor.Value) string {
	s, _ := v.(cbor.String)
	return string(s)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
