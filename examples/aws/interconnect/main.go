// Command interconnect drives AWS Interconnect on Stackyard over the Smithy
// RPC v2 CBOR protocol: it lists partner environments and the account's
// Direct Connect gateways, creates a connection and waits for it to become
// available, raises its bandwidth, accepts a partner's connection proposal,
// and deletes both connections.
//
// The SDK has no Interconnect module in this repository's go.mod, so requests
// are encoded with smithy-go's CBOR package (what the SDK's rpc-v2-cbor
// clients use) and signed by hand.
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
	"github.com/aws/smithy-go/encoding/cbor"
)

const service, signingName = "Interconnect", "interconnect"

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
	fmt.Printf("Stackyard Interconnect client (rpc-v2-cbor) using %s\n", c.endpoint)

	for _, e := range c.call("ListEnvironments", cbor.Map{})["environments"].(cbor.List) {
		env := e.(cbor.Map)
		fmt.Printf("environment %s (%s) in %s: %s\n", str(env["environmentId"]), str(env["type"]), str(env["location"]), str(env["state"]))
	}
	points := c.call("ListAttachPoints", cbor.Map{"environmentId": cbor.String("aws-gcp-us-east4")})["attachPoints"].(cbor.List)
	gateway := str(points[0].(cbor.Map)["identifier"])
	fmt.Printf("attaching to Direct Connect gateway %s (%s)\n", gateway, str(points[0].(cbor.Map)["name"]))
	attach := cbor.Map{"directConnectGateway": cbor.String(gateway)}

	conn := c.call("CreateConnection", cbor.Map{
		"environmentId": cbor.String("aws-gcp-us-east4"), "bandwidth": cbor.String("1Gbps"), "attachPoint": attach,
		"description": cbor.String("analytics link"), "tags": cbor.Map{"team": cbor.String("data")},
	})["connection"].(cbor.Map)
	id := str(conn["id"])
	fmt.Printf("connection %s created: %s, activation key %s\n", id, str(conn["state"]), str(conn["activationKey"]))
	c.waitState(id, "available")

	c.call("UpdateConnection", cbor.Map{"identifier": cbor.String(id), "bandwidth": cbor.String("5Gbps")})
	c.waitState(id, "available")

	key := fmt.Sprintf("ICX1:aws-azure-eastus:2Gbps:partner-%d", time.Now().UnixNano())
	proposal := c.call("DescribeConnectionProposal", cbor.Map{"activationKey": cbor.String(key)})
	fmt.Printf("proposal from %s: %s in %s\n", str(proposal["environmentId"]), str(proposal["bandwidth"]), str(proposal["location"]))
	accepted := c.call("AcceptConnectionProposal", cbor.Map{"activationKey": cbor.String(key), "attachPoint": attach})["connection"].(cbor.Map)
	c.waitState(str(accepted["id"]), "available")

	for _, s := range c.call("ListConnections", cbor.Map{"state": cbor.String("available")})["connections"].(cbor.List) {
		cs := s.(cbor.Map)
		fmt.Printf("  %s %s %s tier %v\n", str(cs["id"]), str(cs["environmentId"]), str(cs["bandwidth"]), cs["billingTier"])
	}
	for _, cid := range []string{id, str(accepted["id"])} {
		c.call("DeleteConnection", cbor.Map{"identifier": cbor.String(cid)})
		c.waitState(cid, "deleted")
	}
}

func (c client) waitState(id, want string) {
	for i := 0; i < 30; i++ {
		conn := c.call("GetConnection", cbor.Map{"identifier": cbor.String(id)})["connection"].(cbor.Map)
		if str(conn["state"]) == want {
			fmt.Printf("connection %s is %s (%s)\n", id, want, str(conn["bandwidth"]))
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	exitf("connection %s never became %s", id, want)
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
