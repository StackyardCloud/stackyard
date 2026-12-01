// Command s3-files creates an Amazon S3 Files file system over a versioned
// Stackyard S3 bucket, mounts it into an EC2 subnet, adds an access point and
// a file system policy, and tears it down with forceDelete.
//
// The SDK has no S3 Files module in this repository's go.mod, so S3 Files
// requests are signed by hand; S3 and EC2 use the SDK.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard S3 Files client using %s\n", c.endpoint)
	ctx := context.Background()
	cfg := aws.Config{Region: c.region, Credentials: c.creds}
	s3c := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(c.endpoint)
		o.UsePathStyle = true
	})
	ec := ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(c.endpoint) })

	bucket := fmt.Sprintf("files-%d", time.Now().UnixNano()%1_000_000_000)
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		exitf("CreateBucket: %v", err)
	}
	if _, err := s3c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
		exitf("PutBucketVersioning: %v", err)
	}
	vpc, err := ec.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.77.0.0/16")})
	if err != nil {
		exitf("CreateVpc: %v", err)
	}
	subnet, err := ec.CreateSubnet(ctx, &ec2.CreateSubnetInput{VpcId: vpc.Vpc.VpcId, CidrBlock: aws.String("10.77.1.0/24"), AvailabilityZone: aws.String("us-east-1a")})
	if err != nil {
		exitf("CreateSubnet: %v", err)
	}
	sg, err := ec.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{GroupName: aws.String(bucket), Description: aws.String("NFS clients"), VpcId: vpc.Vpc.VpcId})
	if err != nil {
		exitf("CreateSecurityGroup: %v", err)
	}

	fs := c.call("s3files", http.MethodPut, "/file-systems", map[string]any{
		"bucket": "arn:aws:s3:::" + bucket, "prefix": "shared/", "roleArn": "arn:aws:iam::123456789012:role/s3files",
		"tags": []any{map[string]any{"key": "Name", "value": "team-share"}},
	}, http.StatusCreated)
	id := fs["fileSystemId"].(string)
	fmt.Printf("file system %s (%s) on %s\n", id, fs["status"], fs["bucket"])
	for i := 0; i < 20 && c.call("s3files", http.MethodGet, "/file-systems/"+id, nil, http.StatusOK)["status"] != "available"; i++ {
		time.Sleep(200 * time.Millisecond)
	}

	mt := c.call("s3files", http.MethodPut, "/mount-targets", map[string]any{
		"fileSystemId": id, "subnetId": aws.ToString(subnet.Subnet.SubnetId), "securityGroups": []string{aws.ToString(sg.GroupId)},
	}, http.StatusOK)
	fmt.Printf("mount target %s at %s in %s (%s)\n", mt["mountTargetId"], mt["ipv4Address"], mt["vpcId"], mt["availabilityZoneId"])
	ap := c.call("s3files", http.MethodPut, "/access-points", map[string]any{
		"fileSystemId": id, "posixUser": map[string]any{"uid": 1000, "gid": 1000},
		"rootDirectory": map[string]any{"path": "/home", "creationPermissions": map[string]any{"ownerUid": 1000, "ownerGid": 1000, "permissions": "750"}},
	}, http.StatusOK)
	fmt.Printf("access point %s\n", ap["accessPointArn"])
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"s3files:ClientMount","Resource":"*"}]}`
	c.call("s3files", http.MethodPut, "/file-systems/"+id+"/policy", map[string]any{"policy": policy}, http.StatusOK)
	sync := c.call("s3files", http.MethodGet, "/file-systems/"+id+"/synchronization-configuration", nil, http.StatusOK)
	fmt.Printf("import rules %v, expiration rules %v\n", sync["importDataRules"], sync["expirationDataRules"])

	c.call("s3files", http.MethodDelete, "/file-systems/"+id+"?forceDelete=true", nil, http.StatusNoContent)
	left := c.call("s3files", http.MethodGet, "/file-systems", nil, http.StatusOK)["fileSystems"].([]any)
	fmt.Printf("file system deleted; %d left\n", len(left))
}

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

// call sends a SigV4-signed REST JSON request and decodes the reply; a
// status other than want exits.
func (c client) call(signing, method, path string, payload any, want int) map[string]any {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			exitf("%s %s: %v", method, path, err)
		}
	}
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, signing, c.region, time.Now()); err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		exitf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			exitf("%s %s: decode: %v", method, path, err)
		}
	}
	return out
}

func getenv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
