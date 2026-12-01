// Command networksecuritymanager defines an internet firewall rule, policy
// and VPC scope in AWS Network Security Manager on Stackyard, publishes a
// deployment, waits for the covered VPCs to come into sync, and shows the
// Network Firewall policy the deployment created, a policy snapshot and a
// generated WAF rule group.
//
// The SDK has no Network Security Manager module in this repository's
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
	fmt.Printf("Stackyard Network Security Manager client using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)

	rule := c.call(http.MethodPost, "/rules", map[string]any{"ruleName": "block-telnet-" + suffix, "firewallType": "IGW_FIREWALL",
		"ruleType": "INSPECTION", "configuration": map[string]any{"RulesString": "drop tcp any any -> any 23 (msg:\"telnet\"; sid:1;)"}}, http.StatusCreated)
	policy := c.call(http.MethodPost, "/policies", map[string]any{"policyName": "edge-" + suffix, "priority": 10, "firewallType": "IGW_FIREWALL",
		"associatedTemplateAndRuleList": []any{map[string]any{"ruleIdentifier": rule["ruleArn"]}},
		"policyConfiguration": map[string]any{"remediationEnabled": true, "resourcesCleanUp": true,
			"igwFirewallConfig": map[string]any{"defaultSubnetConnectivity": "flexible"}}}, http.StatusCreated)
	scope := c.call(http.MethodPost, "/scopes", map[string]any{"scopeName": "all-vpcs-" + suffix, "scopeConfiguration": map[string]any{
		"resourceScopes": map[string]any{"AWS::EC2::VPC": map[string]any{"includeAll": true}}}}, http.StatusCreated)
	dep := c.call(http.MethodPost, "/deployments", map[string]any{"deploymentName": "edge-" + suffix,
		"deploymentConfiguration": map[string]any{"enableCrossAccountVisibility": false},
		"associatedPolicyList":    []any{map[string]any{"policyIdentifier": policy["policyId"]}},
		"associatedScopeList":     []any{map[string]any{"scopeIdentifier": scope["scopeId"]}}}, http.StatusCreated)
	depID := dep["deploymentId"].(string)
	fmt.Printf("deployment %s is %s\n", depID, dep["status"])
	for _, raw := range dep["deploymentCoverage"].([]any) {
		cov := raw.(map[string]any)
		fmt.Printf("  %s protects %v\n", cov["firewallType"], cov["inScopeResourceTypes"])
	}

	for i := 0; ; i++ {
		rows := c.call(http.MethodGet, "/resource-sync-statuses?deploymentIdentifier="+depID, nil, http.StatusOK)["resourceSynchronizationStatuses"].([]any)
		inSync := len(rows) > 0
		for _, raw := range rows {
			row := raw.(map[string]any)
			fmt.Printf("  %s %s\n", row["resourceArn"], row["synchronizationStatus"])
			inSync = inSync && row["synchronizationStatus"] == "IN_SYNC"
		}
		if inSync {
			break
		}
		if i > 20 {
			exitf("resources never came into sync")
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, raw := range c.networkFirewall("ListFirewallPolicies", map[string]any{})["FirewallPolicies"].([]any) {
		if p := raw.(map[string]any); strings.Contains(fmt.Sprint(p["Name"]), depID) {
			fmt.Printf("network firewall policy %s\n", p["Arn"])
		}
	}

	snap := c.call(http.MethodPost, "/policies/"+policy["policyId"].(string)+"/snapshots", map[string]any{}, http.StatusCreated)
	fmt.Printf("snapshot %s (version %s)\n", snap["policyArn"], snap["version"])
	gen := c.call(http.MethodPost, "/GenerateRuleConfiguration", map[string]any{"prompt": "Block SQL injection and allow at most 500 requests per IP",
		"ruleFirewallType": "WAF", "ruleType": "INSPECTION"}, http.StatusOK)
	fmt.Printf("generated: %s\n%s\n", gen["description"], gen["configuration"])
}

// networkFirewall calls a Network Firewall JSON operation.
func (c client) networkFirewall(op string, payload any) map[string]any {
	return c.do("network-firewall", http.MethodPost, "/", payload, http.StatusOK, map[string]string{
		"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "NetworkFirewall_20201112." + op,
	})
}

// call sends a Network Security Manager REST request and expects status want.
func (c client) call(method, path string, payload any, want int) map[string]any {
	return c.do("network-security-manager", method, path, payload, want, map[string]string{"Content-Type": "application/json"})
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
