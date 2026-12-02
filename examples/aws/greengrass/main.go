// Command greengrass runs AWS IoT Greengrass V1 against Stackyard: define a
// core, create a group whose version uses it, deploy the group and wait for
// the deployment to succeed, read the group CA, publish the core's
// connectivity info, then reset the deployments and delete the group.
//
// Requests are signed by hand (service greengrass, REST JSON).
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
	fmt.Printf("Stackyard Greengrass V1 client using %s\n", c.endpoint)
	call := func(method, path string, body any) map[string]any {
		return c.call("greengrass", method, path, body, "")
	}

	core := call(http.MethodPost, "/greengrass/definition/cores", map[string]any{
		"Name": "line-1-core",
		"InitialVersion": map[string]any{"Cores": []any{map[string]any{
			"Id": "core", "SyncShadow": true,
			"ThingArn":       "arn:aws:iot:us-east-1:123456789012:thing/line-1-core",
			"CertificateArn": "arn:aws:iot:us-east-1:123456789012:cert/0123456789abcdef",
		}}},
	})
	group := call(http.MethodPost, "/greengrass/groups", map[string]any{
		"Name":           fmt.Sprintf("factory-%d", time.Now().UnixNano()%1e9),
		"InitialVersion": map[string]any{"CoreDefinitionVersionArn": core["LatestVersionArn"]},
	})
	gid, _ := group["Id"].(string)
	fmt.Println("group:", gid, "version:", group["LatestVersion"])

	dep := call(http.MethodPost, "/greengrass/groups/"+gid+"/deployments", map[string]any{
		"DeploymentType": "NewDeployment", "GroupVersionId": group["LatestVersion"],
	})
	statusPath := "/greengrass/groups/" + gid + "/deployments/" + dep["DeploymentId"].(string) + "/status"
	for status := ""; status != "Success"; time.Sleep(200 * time.Millisecond) {
		status, _ = call(http.MethodGet, statusPath, nil)["DeploymentStatus"].(string)
		fmt.Println("deployment:", status)
	}

	ca := call(http.MethodPost, "/greengrass/groups/"+gid+"/certificateauthorities", nil)["GroupCertificateAuthorityArn"].(string)
	caID := ca[strings.LastIndexByte(ca, '/')+1:]
	pem, _ := call(http.MethodGet, "/greengrass/groups/"+gid+"/certificateauthorities/"+caID, nil)["PemEncodedCertificate"].(string)
	fmt.Println("group CA:", strings.SplitN(pem, "\n", 2)[0])

	call(http.MethodPut, "/greengrass/things/line-1-core/connectivityInfo", map[string]any{
		"ConnectivityInfo": []any{map[string]any{"Id": "lan", "HostAddress": "192.0.2.10", "PortNumber": 8883}},
	})
	fmt.Println("connectivity:", call(http.MethodGet, "/greengrass/things/line-1-core/connectivityInfo", nil)["ConnectivityInfo"])

	call(http.MethodPost, "/greengrass/groups/"+gid+"/deployments/$reset", map[string]any{})
	call(http.MethodDelete, "/greengrass/groups/"+gid, nil)
	fmt.Println("reset and deleted group", gid)
}

// call sends a JSON request signed for service (or unsigned with a bearer
// token) and exits unless it returns 2xx.
func (c client) call(service, method, path string, payload any, bearer string) map[string]any {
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
	if bearer != "" {
		req.Header.Set("X-Amz-Bearer", bearer)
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
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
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

func newClient() client {
	return client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
}

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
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
