// Command route53-global-resolver builds a Route 53 Global Resolver on
// Stackyard: a resolver and DNS view, a firewall domain list with a BLOCK
// rule, an access source and access token, and a Route 53 hosted zone
// association; then it disables the view and deletes the resolver.
//
// The SDK has no Route 53 Global Resolver (or Route 53) module in this
// repository's go.mod, so requests are signed by hand.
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
	"net/url"
	"os"
	"regexp"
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
		region:   getenv("AWS_REGION", "us-east-2"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
	fmt.Printf("Stackyard Route 53 Global Resolver client using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000_000)

	gr := c.call("POST", "/global-resolver", map[string]any{
		"name": "corp-" + suffix, "regions": []string{"us-east-1", "us-west-2"}, "tags": map[string]string{"team": "dns"},
	})
	id := gr["id"].(string)
	fmt.Printf("global resolver %s (%s) at %v\n", id, gr["status"], gr["ipv4Addresses"])
	c.wait("/global-resolver/"+id, "OPERATIONAL")

	view := c.call("POST", "/dns-views/"+id, map[string]any{"name": "office", "dnssecValidation": "ENABLED"})
	viewID, viewArn := view["id"].(string), view["arn"].(string)
	c.wait("/dns-views/"+viewID, "OPERATIONAL")

	list := c.call("POST", "/firewall-domain-lists/"+id, map[string]any{"name": "blocked"})
	listID := list["id"].(string)
	c.call("PATCH", "/firewall-domain-lists/"+listID+"/domains", map[string]any{
		"operation": "ADD", "domains": []string{"malware.example", "*.tracker.example"},
	})
	domains := c.call("GET", "/firewall-domain-lists/"+listID+"/domains", nil)["domains"]
	fmt.Printf("domain list %s holds %v\n", listID, domains)
	rule := c.call("POST", "/firewall-rules", map[string]any{
		"name": "block-bad", "dnsViewId": viewID, "firewallDomainListId": listID,
		"action": "BLOCK", "blockResponse": "NXDOMAIN", "priority": 10,
	})
	fmt.Printf("rule %s: %s with %s\n", rule["id"], rule["action"], rule["blockResponse"])

	src := c.call("POST", "/access-sources", map[string]any{"dnsViewId": viewID, "protocol": "DOH", "cidr": "203.0.113.0/24"})
	fmt.Printf("access source %s allows %s over %s\n", src["id"], src["cidr"], src["protocol"])
	token := c.call("POST", "/tokens/"+viewID, map[string]any{"name": "laptops"})
	fmt.Printf("access token %s issued (%d-character secret, shown only once)\n", token["id"], len(token["value"].(string)))
	if got := c.call("GET", "/tokens/"+token["id"].(string), nil); got["value"] != nil && got["value"] != "" {
		exitf("GetAccessToken returned the secret")
	}

	zone := c.createHostedZone("corp-" + suffix + ".example")
	assoc := c.call("POST", "/hosted-zone-associations/"+zone, map[string]any{"name": "corp-zone", "resourceArn": viewArn})
	fmt.Printf("hosted zone %s (%s) associated with view %s\n", zone, assoc["hostedZoneName"], viewID)

	c.call("PATCH", "/dns-views/"+viewID+"/disable", nil)
	c.wait("/dns-views/"+viewID, "DISABLED")
	c.call("DELETE", "/global-resolver/"+id, nil)
	fmt.Println("global resolver deleted")
}

// wait polls a Get path until the resource reports want.
func (c client) wait(path, want string) {
	for i := 0; i < 40; i++ {
		if out := c.call("GET", path, nil); out["status"] == want {
			fmt.Printf("%s is %s\n", path, want)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("%s never reported %s", path, want)
}

var zoneIDPattern = regexp.MustCompile(`<Id>/hostedzone/([^<]+)</Id>`)

// createHostedZone creates a Route 53 hosted zone and returns its ID.
func (c client) createHostedZone(name string) string {
	body := `<?xml version="1.0" encoding="UTF-8"?><CreateHostedZoneRequest xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Name>` +
		name + `</Name><CallerReference>` + name + `</CallerReference></CreateHostedZoneRequest>`
	raw := c.send("route53", "POST", "/2013-04-01/hostedzone", []byte(body), "application/xml", http.StatusCreated, http.StatusOK)
	m := zoneIDPattern.FindSubmatch(raw)
	if m == nil {
		exitf("CreateHostedZone: no zone ID in %s", raw)
	}
	return string(m[1])
}

func (c client) call(method, path string, payload any) map[string]any {
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			exitf("%s %s: %v", method, path, err)
		}
	}
	raw := c.send("route53globalresolver", method, path, body, "application/json", http.StatusOK)
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		exitf("%s %s: decode: %v", method, path, err)
	}
	return out
}

func (c client) send(service, method, path string, body []byte, contentType string, ok ...int) []byte {
	ctx := context.Background()
	u, err := url.Parse(c.endpoint + path)
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		exitf("%s %s: %v", method, path, err)
	}
	req.ContentLength = int64(len(body))
	if body != nil {
		req.Header.Set("Content-Type", contentType)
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
	for _, status := range ok {
		if resp.StatusCode == status {
			return raw
		}
	}
	exitf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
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
