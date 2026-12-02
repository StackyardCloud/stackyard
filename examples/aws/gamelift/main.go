// Command gamelift drives Amazon GameLift Servers on Stackyard over the Smithy
// RPC v2 CBOR protocol: it uploads a server build to S3 and registers it,
// creates a Realtime script fleet and waits for it to become ACTIVE, starts a
// game session with players, places another through a queue, and matches two
// players with FlexMatch before deleting the fleet.
//
// The SDK's GameLift module isn't in this repository's go.mod, so requests are
// encoded with smithy-go's CBOR package (what the SDK's rpc-v2-cbor clients
// use) and signed by hand. S3 uses the SDK.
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
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/encoding/cbor"
)

const service, signingName = "GameLift", "gamelift"

type client struct {
	endpoint, region string
	creds            aws.CredentialsProvider
}

func main() {
	ctx := context.Background()
	c := client{
		endpoint: strings.TrimRight(getenv("STACKYARD_ENDPOINT", "http://localhost:4566"), "/"),
		region:   getenv("AWS_REGION", "us-east-1"),
		creds: credentials.NewStaticCredentialsProvider(
			getenv("AWS_ACCESS_KEY_ID", "stackyard"), getenv("AWS_SECRET_ACCESS_KEY", "stackyard"), ""),
	}
	fmt.Printf("Stackyard GameLift client (rpc-v2-cbor) using %s\n", c.endpoint)
	run := fmt.Sprintf("%d", time.Now().UnixNano())

	// A server build in the caller's own S3 bucket; GameLift reads it as
	// gamelift.amazonaws.com.
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(c.region), config.WithCredentialsProvider(c.creds))
	if err != nil {
		exitf("config: %v", err)
	}
	s3c := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(c.endpoint)
		o.UsePathStyle = true
	})
	bucket := "gamelift-builds-" + run
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		exitf("create bucket: %v", err)
	}
	if _, err := s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("server.zip"),
		Body: strings.NewReader("pretend this is a zipped game server")}); err != nil {
		exitf("put build: %v", err)
	}
	build := c.call("CreateBuild", cbor.Map{"Name": cbor.String("arena-server"), "Version": cbor.String("1.0"),
		"StorageLocation": cbor.Map{"Bucket": cbor.String(bucket), "Key": cbor.String("server.zip"),
			"RoleArn": cbor.String("arn:aws:iam::123456789012:role/gamelift-s3")}})["Build"].(cbor.Map)
	fmt.Printf("build %s is %s (%v bytes)\n", str(build["BuildId"]), str(build["Status"]), build["SizeOnDisk"])

	script := c.call("CreateScript", cbor.Map{"Name": cbor.String("realtime"), "ZipFile": cbor.Slice("console.log('hi')")})["Script"].(cbor.Map)
	fleet := c.call("CreateFleet", cbor.Map{
		"Name": cbor.String("arena"), "ScriptId": script["ScriptId"], "EC2InstanceType": cbor.String("c5.large"),
		"RuntimeConfiguration": cbor.Map{"ServerProcesses": cbor.List{cbor.Map{
			"LaunchPath": cbor.String("/local/game/index.js"), "ConcurrentExecutions": cbor.Uint(4)}}},
		"EC2InboundPermissions": cbor.List{cbor.Map{"FromPort": cbor.Uint(7000), "ToPort": cbor.Uint(7100),
			"IpRange": cbor.String("0.0.0.0/0"), "Protocol": cbor.String("UDP")}},
	})["FleetAttributes"].(cbor.Map)
	fleetID := str(fleet["FleetId"])
	c.waitFleet(fleetID)

	gs := c.call("CreateGameSession", cbor.Map{"FleetId": cbor.String(fleetID), "MaximumPlayerSessionCount": cbor.Uint(4),
		"Name": cbor.String("lobby")})["GameSession"].(cbor.Map)
	arn := str(gs["GameSessionId"])
	for i := 0; i < 20 && str(gs["Status"]) != "ACTIVE"; i++ {
		time.Sleep(250 * time.Millisecond)
		gs = c.call("DescribeGameSessions", cbor.Map{"GameSessionId": cbor.String(arn)})["GameSessions"].(cbor.List)[0].(cbor.Map)
	}
	fmt.Printf("game session %s on %s:%v is %s\n", arn, str(gs["IpAddress"]), gs["Port"], str(gs["Status"]))
	players := c.call("CreatePlayerSessions", cbor.Map{"GameSessionId": cbor.String(arn),
		"PlayerIds": cbor.List{cbor.String("ada"), cbor.String("grace")}})["PlayerSessions"].(cbor.List)
	fmt.Printf("%d players reserved\n", len(players))

	queue := c.call("CreateGameSessionQueue", cbor.Map{"Name": cbor.String("arena-queue-" + run),
		"Destinations": cbor.List{cbor.Map{"DestinationArn": fleet["FleetArn"]}}})["GameSessionQueue"].(cbor.Map)
	placement := "placement-" + run
	c.call("StartGameSessionPlacement", cbor.Map{"PlacementId": cbor.String(placement), "GameSessionQueueName": queue["Name"],
		"MaximumPlayerSessionCount": cbor.Uint(4), "DesiredPlayerSessions": cbor.List{cbor.Map{"PlayerId": cbor.String("linus")}}})
	p := c.waitFor("placement", func() cbor.Map {
		return c.call("DescribeGameSessionPlacement", cbor.Map{"PlacementId": cbor.String(placement)})["GameSessionPlacement"].(cbor.Map)
	}, "FULFILLED")
	fmt.Printf("placement %s put %d player(s) on %s\n", placement, len(p["PlacedPlayerSessions"].(cbor.List)), str(p["GameSessionArn"]))

	rules := `{"ruleLanguageVersion":"1.0","playerAttributes":[{"name":"skill","type":"number","default":10}],
"teams":[{"name":"red","minPlayers":1,"maxPlayers":1},{"name":"blue","minPlayers":1,"maxPlayers":1}],
"rules":[{"name":"fair","type":"batchDistance","batchAttribute":"skill","maxDistance":15}]}`
	c.call("CreateMatchmakingRuleSet", cbor.Map{"Name": cbor.String("duel-" + run), "RuleSetBody": cbor.String(rules)})
	c.call("CreateMatchmakingConfiguration", cbor.Map{"Name": cbor.String("duel-" + run), "RuleSetName": cbor.String("duel-" + run),
		"RequestTimeoutSeconds": cbor.Uint(60), "AcceptanceRequired": cbor.Bool(false), "FlexMatchMode": cbor.String("WITH_QUEUE"),
		"GameSessionQueueArns": cbor.List{queue["GameSessionQueueArn"]}})
	for _, p := range []struct {
		id    string
		skill float64
	}{{"alan", 20}, {"barbara", 28}} {
		c.call("StartMatchmaking", cbor.Map{"ConfigurationName": cbor.String("duel-" + run), "TicketId": cbor.String(p.id + "-" + run),
			"Players": cbor.List{cbor.Map{"PlayerId": cbor.String(p.id), "PlayerAttributes": cbor.Map{"skill": cbor.Map{"N": cbor.Float64(p.skill)}}}}})
	}
	ticket := c.waitFor("ticket", func() cbor.Map {
		return c.call("DescribeMatchmaking", cbor.Map{"TicketIds": cbor.List{cbor.String("alan-" + run)}})["TicketList"].(cbor.List)[0].(cbor.Map)
	}, "COMPLETED")
	conn := ticket["GameSessionConnectionInfo"].(cbor.Map)
	fmt.Printf("alan was matched into %s on team %s\n", str(conn["GameSessionArn"]),
		str(ticket["Players"].(cbor.List)[0].(cbor.Map)["Team"]))

	c.call("DeleteMatchmakingConfiguration", cbor.Map{"Name": cbor.String("duel-" + run)})
	c.call("DeleteFleet", cbor.Map{"FleetId": cbor.String(fleetID)})
	c.waitFor("fleet", func() cbor.Map {
		return c.call("DescribeFleetAttributes", cbor.Map{"FleetIds": cbor.List{cbor.String(fleetID)}})["FleetAttributes"].(cbor.List)[0].(cbor.Map)
	}, "TERMINATED")
	fmt.Println("fleet deleted")
}

func (c client) waitFleet(id string) {
	seen := ""
	for i := 0; i < 60; i++ {
		attrs := c.call("DescribeFleetAttributes", cbor.Map{"FleetIds": cbor.List{cbor.String(id)}})["FleetAttributes"].(cbor.List)[0].(cbor.Map)
		if s := str(attrs["Status"]); s != seen {
			fmt.Printf("fleet %s is %s\n", id, s)
			seen = s
		}
		if seen == "ACTIVE" {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("fleet %s never became ACTIVE", id)
}

func (c client) waitFor(what string, get func() cbor.Map, want string) cbor.Map {
	for i := 0; i < 60; i++ {
		v := get()
		if str(v["Status"]) == want {
			return v
		}
		time.Sleep(250 * time.Millisecond)
	}
	exitf("%s never became %s", what, want)
	return nil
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
