// Command cloudwatch-omni drives Amazon CloudWatch Omni on Stackyard over the
// Smithy RPC v2 CBOR protocol: it writes events to a CloudWatch Logs group,
// creates a domain and a space, queries the group with a telemetry query, saves the
// query as a view, sets up an alert that runs as an access profile, publishes
// a dashboard and cleans everything up.
//
// The SDK has no CloudWatch Omni module in this repository's go.mod, so
// requests are encoded with smithy-go's CBOR package (what the SDK's
// rpc-v2-cbor clients use) and signed by hand.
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

// CloudWatch Omni is signed with CloudWatch's signing name.
const service, signingName = "CloudWatchOmniFrontend", "cloudwatch"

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
	fmt.Printf("Stackyard CloudWatch Omni client (rpc-v2-cbor) using %s\n", c.endpoint)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1000000)

	domain := c.call("CreateDomain", cbor.Map{"name": cbor.String("observability-" + suffix), "identityProviders": cbor.List{cbor.String("IAM")}})["domain"].(cbor.Map)
	domainID := str(domain["domainId"])
	fmt.Printf("domain %s at %s\n", domainID, str(domain["domainEndpointUrl"]))
	space := c.call("CreateSpace", cbor.Map{
		"name": cbor.String("production"), "domainId": cbor.String(domainID),
		"dataAccessRoleArn": cbor.String("arn:aws:iam::123456789012:role/OmniDataAccess"),
	})["space"].(cbor.Map)
	spaceID := str(space["spaceId"])
	fmt.Printf("space %s (%s)\n", spaceID, str(space["status"]))

	// Telemetry queries read CloudWatch Logs log groups.
	group := "/example/omni-" + suffix
	c.logs("CreateLogGroup", `{"logGroupName":"`+group+`"}`)
	c.logs("CreateLogStream", `{"logGroupName":"`+group+`","logStreamName":"web"}`)
	now := time.Now().UnixMilli()
	c.logs("PutLogEvents", fmt.Sprintf(`{"logGroupName":%q,"logStreamName":"web","logEvents":[`+
		`{"timestamp":%d,"message":"{\"level\":\"error\",\"latency\":420}"},`+
		`{"timestamp":%d,"message":"{\"level\":\"info\",\"latency\":35}"}]}`, group, now, now+1))
	session := str(c.call("StartTelemetryQuerySession", cbor.Map{"sessionName": cbor.String("example")})["sessionId"])
	query := str(c.call("StartTelemetryQuery", cbor.Map{
		"sessionId": cbor.String(session), "queryString": cbor.String(`SELECT level, latency FROM "` + group + `" WHERE latency > 100`),
	})["queryId"])
	for i := 0; ; i++ {
		res := c.call("GetTelemetryQueryResults", cbor.Map{"queryId": cbor.String(query)})
		if status := str(res["status"]); status == "Failed" || status == "Cancelled" {
			exitf("query %s %s", query, status)
		}
		if str(res["status"]) == "Complete" {
			rows, _ := res["rows"].(cbor.List)
			fmt.Printf("query %s: %d row(s)\n", query, len(rows))
			for _, r := range rows {
				row := r.(cbor.Map)
				fmt.Printf("  level=%s latency=%s\n", str(row["level"]), str(row["latency"]))
			}
			break
		}
		if i == 30 {
			exitf("query %s never completed", query)
		}
		time.Sleep(500 * time.Millisecond)
	}
	view := "view.default_" + suffix
	c.call("CreateView", cbor.Map{"name": cbor.String(view), "definition": cbor.String(`SELECT * FROM "` + group + `" WHERE level = 'error'`)})

	// An alert on the view runs as an access profile.
	profile := str(c.call("CreateAccessProfile", cbor.Map{"spaceId": cbor.String(spaceID), "name": cbor.String("alert-runner")})["accessProfile"].(cbor.Map)["profileId"])
	alert := c.call("CreateAlert", cbor.Map{
		"spaceId": cbor.String(spaceID), "profileId": cbor.String(profile), "name": cbor.String("log-volume"),
		"rule": cbor.Map{"telemetryRule": cbor.Map{
			"query":      cbor.Map{"language": cbor.String("SQL"), "expression": cbor.String("SELECT COUNT(*) FROM " + view)},
			"condition":  cbor.Map{"comparator": cbor.String("GT"), "warningThreshold": cbor.Float64(1000), "criticalThreshold": cbor.Float64(10000)},
			"evaluation": cbor.Map{"intervalSeconds": cbor.Uint(60)},
		}},
	})["alert"].(cbor.Map)
	fmt.Printf("alert %s is %s\n", str(alert["name"]), str(alert["state"].(cbor.Map)["value"]))

	dash := c.call("CreateOmniDashboard", cbor.Map{
		"spaceId": cbor.String(spaceID), "name": cbor.String("overview"), "body": cbor.String(`{"widgets":[{"type":"query","view":"` + view + `"}]}`),
	})["omniDashboard"].(cbor.Map)
	fmt.Printf("dashboard %s created\n", str(dash["dashboardId"]))

	graph := c.call("GetContextGraph", cbor.Map{
		"startTime": &cbor.Tag{ID: 1, Value: cbor.Float64(float64(time.Now().Add(-24 * time.Hour).Unix()))},
		"endTime":   &cbor.Tag{ID: 1, Value: cbor.Float64(float64(time.Now().Add(time.Hour).Unix()))},
	})["nodes"].(cbor.List)
	fmt.Printf("context graph: %d node(s)\n", len(graph))

	c.call("DeleteAlert", cbor.Map{"spaceId": cbor.String(spaceID), "alertId": alert["alertId"]})
	c.call("DeleteView", cbor.Map{"name": cbor.String(view)})
	c.call("StopTelemetryQuerySession", cbor.Map{"sessionId": cbor.String(session)})
	c.call("DeleteSpace", cbor.Map{"spaceId": cbor.String(spaceID)})
	c.call("DeleteDomain", cbor.Map{"domainId": cbor.String(domainID)})
	c.logs("DeleteLogGroup", `{"logGroupName":"`+group+`"}`)
	fmt.Println("cleaned up")
}

// logs sends one CloudWatch Logs JSON request.
func (c client) logs(op, body string) {
	req, err := http.NewRequest(http.MethodPost, c.endpoint+"/", strings.NewReader(body))
	if err != nil {
		exitf("%s: %v", op, err)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Logs_20140328."+op)
	creds, err := c.creds.Retrieve(context.Background())
	if err != nil {
		exitf("credentials: %v", err)
	}
	sum := sha256.Sum256([]byte(body))
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, req, hex.EncodeToString(sum[:]), "logs", c.region, time.Now()); err != nil {
		exitf("sign %s: %v", op, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		exitf("%s: %v", op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		exitf("logs %s: %d %s", op, resp.StatusCode, raw)
	}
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
