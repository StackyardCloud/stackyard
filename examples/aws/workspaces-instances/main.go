// Command workspaces-instances drives Amazon WorkSpaces Instances on
// Stackyard over the Smithy RPC v2 CBOR protocol: it picks an instance type,
// creates a workspace instance (a managed instance in the EC2 store), waits
// for it to be allocated, attaches a new volume and checks the attachment
// through the EC2 API, grows the volume, then detaches and deletes it and
// deletes the workspace instance.
//
// The SDK has no WorkSpaces Instances module in this repository's go.mod, so
// requests are encoded with smithy-go's CBOR package (what the SDK's
// rpc-v2-cbor clients use) and signed by hand; EC2 uses the SDK.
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
	"github.com/aws/smithy-go/encoding/cbor"
)

const service, signingName = "EUCMIFrontendAPIService", "workspaces-instances"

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
	fmt.Printf("Stackyard WorkSpaces Instances client (rpc-v2-cbor) using %s\n", c.endpoint)

	types := c.call("ListInstanceTypes", cbor.Map{"InstanceConfigurationFilter": cbor.Map{
		"BillingMode": cbor.String("HOURLY"), "PlatformType": cbor.String("Windows"), "Tenancy": cbor.String("SHARED"),
	}})["InstanceTypes"].(cbor.List)
	instanceType := str(types[0].(cbor.Map)["InstanceType"])
	fmt.Printf("%d instance types run hourly Windows on shared tenancy; using %s\n", len(types), instanceType)

	id := str(c.call("CreateWorkspaceInstance", cbor.Map{
		"ManagedInstance": cbor.Map{"ImageId": cbor.String("ami-0abcdef1234567890"), "InstanceType": cbor.String(instanceType)},
		"Tags":            cbor.List{cbor.Map{"Key": cbor.String("team"), "Value": cbor.String("euc")}},
	})["WorkspaceInstanceId"])
	fmt.Printf("workspace instance %s created\n", id)
	instance := c.waitState(id, "ALLOCATED")

	out, err := c.ec2().DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{instance}})
	if err != nil || len(out.Reservations) != 1 {
		exitf("DescribeInstances %s: %v", instance, err)
	}
	fmt.Printf("EC2 instance %s is %s\n", instance, out.Reservations[0].Instances[0].State.Name)

	vol := str(c.call("CreateVolume", cbor.Map{
		"AvailabilityZone": cbor.String("us-east-1a"), "SizeInGB": cbor.Uint(50), "VolumeType": cbor.String("gp3"),
	})["VolumeId"])
	c.call("AssociateVolume", cbor.Map{"WorkspaceInstanceId": cbor.String(id), "VolumeId": cbor.String(vol), "Device": cbor.String("/dev/sdf")})
	vols, err := c.ec2().DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{vol}})
	if err != nil || len(vols.Volumes) != 1 || len(vols.Volumes[0].Attachments) != 1 {
		exitf("DescribeVolumes %s: %v", vol, err)
	}
	fmt.Printf("volume %s attached to %s as %s\n", vol, aws.ToString(vols.Volumes[0].Attachments[0].InstanceId), aws.ToString(vols.Volumes[0].Attachments[0].Device))

	mod := c.call("ModifyVolume", cbor.Map{"VolumeId": cbor.String(vol), "SizeInGB": cbor.Uint(100)})
	fmt.Printf("volume %s now %v GiB %s\n", vol, mod["TargetSize"], str(mod["TargetVolumeType"]))

	c.call("DisassociateVolume", cbor.Map{"WorkspaceInstanceId": cbor.String(id), "VolumeId": cbor.String(vol)})
	c.call("DeleteVolume", cbor.Map{"VolumeId": cbor.String(vol)})
	c.call("DeleteWorkspaceInstance", cbor.Map{"WorkspaceInstanceId": cbor.String(id)})
	c.waitState(id, "DEALLOCATED")
}

// waitState polls a workspace instance until it reaches want and returns its
// EC2 instance ID.
func (c client) waitState(id, want string) string {
	for i := 0; i < 30; i++ {
		got := c.call("GetWorkspaceInstance", cbor.Map{"WorkspaceInstanceId": cbor.String(id)})
		if str(got["ProvisionState"]) == want {
			instance, _ := got["EC2ManagedInstance"].(cbor.Map)
			fmt.Printf("workspace instance %s is %s\n", id, want)
			return str(instance["InstanceId"])
		}
		time.Sleep(500 * time.Millisecond)
	}
	exitf("workspace instance %s never became %s", id, want)
	return ""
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
		exitf("%s: %d %s: %s", op, resp.StatusCode, str(out["__type"]), str(out["Message"]))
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
