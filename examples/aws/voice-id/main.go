// Command voice-id runs Amazon Voice ID on Stackyard end to end: a KMS key
// and a domain, audio and job manifests in S3, a fraudster registration job
// and a speaker enrollment job (polled until they finish), then an Amazon
// Connect chat contact from the enrolled customer evaluated as a session.
//
// The SDK has no Voice ID, KMS or Connect module in this repository's
// go.mod, so requests are signed by hand.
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
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Voice ID client using %s\n", c.endpoint)
	stamp := fmt.Sprint(time.Now().UnixNano())

	key := c.target("kms", "TrentService.CreateKey", "application/x-amz-json-1.1", map[string]any{"Description": "voice id"})
	keyID := key["KeyMetadata"].(map[string]any)["KeyId"]
	domain := c.target("voiceid", "VoiceID.CreateDomain", "application/x-amz-json-1.0", map[string]any{
		"Name": "contact-center", "ServerSideEncryptionConfiguration": map[string]any{"KmsKeyId": keyID},
	})["Domain"].(map[string]any)["DomainId"].(string)
	fmt.Printf("domain %s\n", domain)

	bucket := "voice-id-" + stamp
	c.s3Put(bucket, "", "")
	c.s3Put(bucket, "audio/customer.wav", "customer voice sample")
	c.s3Put(bucket, "audio/fraudster.wav", "known fraudster voice")
	c.s3Put(bucket, "register.json", `{"Version":"2021-09-17","FraudsterRegistrationRequests":[{"RequestId":"f1","AudioSourceUri":"s3://`+bucket+`/audio/fraudster.wav"}]}`)
	c.s3Put(bucket, "enroll.json", `{"Version":"2021-09-17","SpeakerEnrollmentRequests":[{"RequestId":"s1","SpeakerId":"customer42","AudioSourceUri":"s3://`+bucket+`/audio/customer.wav"}]}`)
	job := func(op, describe, manifest string) {
		started := c.target("voiceid", "VoiceID."+op, "application/x-amz-json-1.0", map[string]any{
			"DomainId": domain, "DataAccessRoleArn": "arn:aws:iam::123456789012:role/voice-id",
			"InputDataConfig":  map[string]any{"S3Uri": "s3://" + bucket + "/" + manifest},
			"OutputDataConfig": map[string]any{"S3Uri": "s3://" + bucket + "/output/"},
		})["Job"].(map[string]any)
		for i := 0; i < 40; i++ {
			j := c.target("voiceid", "VoiceID."+describe, "application/x-amz-json-1.0", map[string]any{"DomainId": domain, "JobId": started["JobId"]})["Job"].(map[string]any)
			if s := j["JobStatus"]; s != "SUBMITTED" && s != "IN_PROGRESS" {
				fmt.Printf("%s %s: %s\n", op, started["JobId"], s)
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		exitf("%s never finished", op)
	}
	job("StartFraudsterRegistrationJob", "DescribeFraudsterRegistrationJob", "register.json")
	job("StartSpeakerEnrollmentJob", "DescribeSpeakerEnrollmentJob", "enroll.json")

	chat := c.json("connect", http.MethodPut, "/contact/chat", nil, map[string]any{
		"InstanceId": "instance-000001", "ContactFlowId": "contact-flow-000001",
		"ParticipantDetails": map[string]any{"DisplayName": "customer42"},
		"InitialMessage":     map[string]any{"ContentType": "text/plain", "Content": "Hi, I'd like to check my account balance."},
	})
	eval := c.target("voiceid", "VoiceID.EvaluateSession", "application/x-amz-json-1.0", map[string]any{"DomainId": domain, "SessionNameOrId": chat["ContactId"]})
	auth := eval["AuthenticationResult"].(map[string]any)
	fraud := eval["FraudDetectionResult"].(map[string]any)
	fmt.Printf("session %s: authentication %s (score %v), fraud risk %s\n", eval["SessionId"], auth["Decision"], auth["Score"], fraud["Decision"])
}

// target sends a JSON-protocol request named by X-Amz-Target.
func (c client) target(service, target, contentType string, payload any) map[string]any {
	return c.json(service, http.MethodPost, "/", map[string]string{"Content-Type": contentType, "X-Amz-Target": target}, payload)
}

// s3Put creates a bucket (key "") or uploads an object.
func (c client) s3Put(bucket, key, data string) {
	path := "/" + bucket
	if key != "" {
		path += "/" + key
	}
	if status, _, raw := c.send("s3", http.MethodPut, path, nil, []byte(data)); status >= 300 {
		exitf("PUT %s: HTTP %d: %s", path, status, raw)
	}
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

// send signs a request for service and returns the status, headers and body.
func (c client) send(service, method, path string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("credentials: %v", err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, service, c.region, time.Now()); err != nil {
		exitf("sign: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// json sends a JSON request and decodes the JSON reply, exiting on errors.
func (c client) json(service, method, path string, headers map[string]string, payload any) map[string]any {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	if headers == nil {
		headers = map[string]string{"Content-Type": "application/json"}
	}
	status, _, raw := c.send(service, method, path, headers, body)
	if status >= 300 {
		exitf("%s %s: HTTP %d: %s", method, path, status, raw)
	}
	out := map[string]any{}
	if len(raw) > 0 {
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
