// Command continuum pushes a small Python service to a CodeCommit repository
// on Stackyard, points an AWS Continuum environment at it, runs a code scan
// and prints the findings, the issues triage opened and the patch proposed
// for one of them.
//
// The SDK has no Continuum or CodeCommit module in this repository's go.mod,
// so requests are signed by hand.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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

const source = `import hashlib
import subprocess

API_TOKEN = "tok-live-1234"

def fingerprint(data):
    return hashlib.sha1(data).hexdigest()

def deploy(target):
    subprocess.run("deploy " + target, shell=True)
`

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
}

func main() {
	c := client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
	fmt.Printf("Stackyard Continuum client using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)
	repo := "payments-" + suffix

	c.codecommit("CreateRepository", map[string]any{"repositoryName": repo})
	c.codecommit("PutFile", map[string]any{"repositoryName": repo, "branchName": "main", "filePath": "service/app.py",
		"fileContent": base64.StdEncoding.EncodeToString([]byte(source)), "commitMessage": "initial import"})

	auth := c.call(http.MethodPost, "/integration-authorizations", map[string]any{"providerType": "GITHUB"}, http.StatusCreated)
	gh := c.call(http.MethodPost, "/integrations", map[string]any{"name": "github-" + suffix, "providerConfiguration": map[string]any{
		"github": map[string]any{"organizationName": "acme", "authorization": map[string]any{"authorizationCode": "example", "state": auth["state"]}},
	}}, http.StatusCreated)
	env := c.call(http.MethodPost, "/environments", map[string]any{"name": "payments-" + suffix, "configuration": map[string]any{
		"codeConfiguration": map[string]any{
			"sourceConfiguration": map[string]any{"repositorySources": []any{map[string]any{
				"integrationId": gh["integrationId"], "repository": "acme/" + repo, "defaultBranch": "main"}}},
			"environmentConfiguration": map[string]any{"patchCreationPolicy": "ENABLED", "scanFrequency": "P1D"},
		}}}, http.StatusCreated)
	envPath := "/environments/" + env["environmentId"].(string)
	fmt.Printf("environment %s scans acme/%s\n", env["environmentId"], repo)

	scan := c.call(http.MethodPost, envPath+"/code-scans", map[string]any{}, http.StatusCreated)["scan"].(map[string]any)
	run := scan["scanRunId"].(string)
	for i := 0; ; i++ {
		s := c.call(http.MethodGet, envPath+"/code-scans/"+run, nil, http.StatusOK)["scan"].(map[string]any)
		fmt.Printf("scan %s: %s\n", run, s["status"])
		if s["status"] == "SUCCEEDED" {
			break
		}
		if s["status"] == "FAILED" || i > 40 {
			exitf("scan did not succeed: %v", s)
		}
		time.Sleep(300 * time.Millisecond)
	}

	var issues []any
	for i := 0; i < 40 && len(issues) == 0; i++ {
		time.Sleep(300 * time.Millisecond)
		issues = c.call(http.MethodGet, envPath+"/code-issues", nil, http.StatusOK)["items"].([]any)
	}
	for _, raw := range c.call(http.MethodGet, envPath+"/code-findings", nil, http.StatusOK)["items"].([]any) {
		f := raw.(map[string]any)
		fmt.Printf("%-13s %-10s %s (%s)\n", f["severity"], f["status"], f["title"], f["filePath"])
	}
	if len(issues) == 0 {
		exitf("triage opened no issues")
	}
	for _, raw := range issues {
		is := raw.(map[string]any)
		fmt.Printf("issue %s [%s] %s\n", is["issueId"], is["severity"], is["name"])
	}
	issuePath := envPath + "/code-issues/" + issues[0].(map[string]any)["issueId"].(string)
	arts := c.call(http.MethodGet, issuePath+"/artifacts?artifactType=REMEDIATION_PROPOSAL", nil, http.StatusOK)["items"].([]any)
	if len(arts) > 0 {
		art := c.call(http.MethodGet, issuePath+"/artifacts/"+arts[0].(map[string]any)["artifactId"].(string), nil, http.StatusOK)
		fmt.Printf("proposed patch:\n%s", art["body"].(map[string]any)["remediationProposal"].(map[string]any)["patch"])
	}
}

// codecommit calls a CodeCommit JSON operation.
func (c client) codecommit(op string, payload any) {
	c.do("codecommit", http.MethodPost, "/", payload, http.StatusOK, map[string]string{
		"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "CodeCommit_20150413." + op,
	})
}

// call sends a Continuum REST request and expects status want.
func (c client) call(method, path string, payload any, want int) map[string]any {
	return c.do("continuum", method, path, payload, want, map[string]string{"Content-Type": "application/json"})
}

func (c client) do(service, method, path string, payload any, want int, headers map[string]string) map[string]any {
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
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, service, c.region, time.Now()); err != nil {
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
