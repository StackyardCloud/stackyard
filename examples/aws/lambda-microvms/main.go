// Command lambdamicrovms runs Lambda MicroVMs on Stackyard: it pushes code to
// Stackyard ECR, builds a microVM image on a managed base image, runs a
// microVM from it, gets a short-lived auth token for two ports, suspends and
// resumes the microVM, and terminates it.
//
// The SDK in this repository's go.mod has no Lambda MicroVMs module, so
// requests are signed by hand (Lambda MicroVMs signs as "lambda").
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
	"github.com/aws/aws-sdk-go-v2/service/ecr"
)

func main() {
	c := newClient()
	fmt.Printf("Stackyard Lambda MicroVMs client using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)

	managed := c.call(http.MethodGet, "/2025-09-09/managed-microvm-images", nil)["items"].([]any)
	base := managed[0].(map[string]any)["imageArn"]
	fmt.Printf("base image %v\n", base)

	name := "sandbox-" + suffix
	img := c.call(http.MethodPost, "/2025-09-09/microvm-images", map[string]any{
		"name": name, "baseImageArn": base, "buildRoleArn": "arn:aws:iam::123456789012:role/microvm-build",
		"codeArtifact":      map[string]any{"uri": c.pushImage("sandbox-" + suffix)},
		"cpuConfigurations": []any{map[string]any{"architecture": "ARM_64"}},
		"resources":         []any{map[string]any{"minimumMemoryInMiB": 1024}},
	})
	fmt.Printf("image %s version %v is %v\n", img["imageArn"], img["imageVersion"], img["state"])
	c.waitFor("/2025-09-09/microvm-images/"+name, "state", "CREATED")
	for _, b := range c.call(http.MethodGet, "/2025-09-09/microvm-images/"+name+"/versions/1/builds", nil)["items"].([]any) {
		m := b.(map[string]any)
		fmt.Printf("  build %v on %v: %v\n", m["buildId"], m["chipset"], m["buildState"])
	}

	vm := c.call(http.MethodPost, "/2025-09-09/microvms", map[string]any{
		"imageIdentifier": name, "maximumDurationInSeconds": 3600,
		"idlePolicy": map[string]any{"maxIdleDurationSeconds": 300, "suspendedDurationSeconds": 3600, "autoResumeEnabled": true},
	})
	id := vm["microvmId"].(string)
	c.waitFor("/2025-09-09/microvms/"+id, "state", "RUNNING")
	fmt.Printf("microVM %s running at %v\n", id, vm["endpoint"])

	token := c.call(http.MethodPost, "/2025-09-09/microvms/"+id+"/auth-token", map[string]any{
		"expirationInMinutes": 10,
		"allowedPorts":        []any{map[string]any{"port": 8080}, map[string]any{"range": map[string]any{"startPort": 9000, "endPort": 9009}}},
	})["authToken"].(map[string]any)
	fmt.Printf("auth token for ports %v expires %v\n", token["allowedPorts"], token["expiresAt"])

	c.call(http.MethodPost, "/2025-09-09/microvms/"+id+"/suspend", nil)
	c.waitFor("/2025-09-09/microvms/"+id, "state", "SUSPENDED")
	c.call(http.MethodPost, "/2025-09-09/microvms/"+id+"/resume", nil)
	c.waitFor("/2025-09-09/microvms/"+id, "state", "RUNNING")
	fmt.Println("suspended and resumed")
	c.call(http.MethodDelete, "/2025-09-09/microvms/"+id, nil)
	done := c.waitFor("/2025-09-09/microvms/"+id, "state", "TERMINATED")
	fmt.Printf("terminated at %v\n", done["terminatedAt"])
	c.call(http.MethodDelete, "/2025-09-09/microvm-images/"+name, nil)
}

// pushImage stores a one-platform image index in Stackyard ECR and returns its URI.
func (c client) pushImage(repo string) string {
	ctx := context.Background()
	api := ecr.New(ecr.Options{Region: c.region, Credentials: c.creds, BaseEndpoint: aws.String(c.endpoint)})
	out, err := api.CreateRepository(ctx, &ecr.CreateRepositoryInput{RepositoryName: aws.String(repo)})
	if err != nil {
		exitf("create repository: %v", err)
	}
	manifest := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":"sha256:` +
		strings.Repeat("d", 64) + `","platform":{"architecture":"arm64","os":"linux"}}]}`
	if _, err := api.PutImage(ctx, &ecr.PutImageInput{
		RepositoryName: aws.String(repo), ImageTag: aws.String("v1"), ImageManifest: aws.String(manifest),
		ImageManifestMediaType: aws.String("application/vnd.oci.image.index.v1+json"),
	}); err != nil {
		exitf("put image: %v", err)
	}
	return aws.ToString(out.Repository.RepositoryUri) + ":v1"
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

// call sends a lambda-signed JSON request and decodes the reply.
func (c client) call(method, path string, payload any) map[string]any {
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
	if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, "lambda", c.region, time.Now()); err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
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

// waitFor polls path until field equals want.
func (c client) waitFor(path, field, want string) map[string]any {
	for i := 0; i < 40; i++ {
		out := c.call(http.MethodGet, path, nil)
		if out[field] == want {
			return out
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("%s never reached %s=%s", path, field, want)
	return nil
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
