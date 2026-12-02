// Command eventbridge-v2 drives Amazon EventBridge V2 on Stackyard over the
// Smithy RPC v2 CBOR protocol: it creates an event bus and waits for it to
// become ACTIVE, subscribes an SQS queue with a filter, publishes events,
// reads the matching one from the queue with the SQS SDK, and cleans up.
//
// The SDK has no EventBridge V2 module in this repository's go.mod, so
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
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go/encoding/cbor"
)

// EventBridge V2 is signed with EventBridge's signing name.
const service, signingName = "AWSEventsV2", "events"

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
	fmt.Printf("Stackyard EventBridge V2 client (rpc-v2-cbor) using %s\n", c.endpoint)
	ctx := context.Background()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1000000)

	q := sqs.NewFromConfig(aws.Config{Region: c.region, Credentials: c.creds}, func(o *sqs.Options) { o.BaseEndpoint = aws.String(c.endpoint) })
	queueName := "orders-big-" + suffix
	created, err := q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(queueName)})
	if err != nil {
		exitf("create queue: %v", err)
	}
	queueArn := "arn:aws:sqs:" + c.region + ":123456789012:" + queueName

	bus := str(c.call("CreateEventBus", cbor.Map{"Name": cbor.String("orders-" + suffix), "Description": cbor.String("order events")})["EventBusArn"])
	for i := 0; str(c.call("DescribeEventBus", cbor.Map{"EventBusArn": cbor.String(bus)})["State"]) != "ACTIVE"; i++ {
		if i == 30 {
			exitf("bus %s never became ACTIVE", bus)
		}
		time.Sleep(500 * time.Millisecond)
	}
	fmt.Printf("event bus %s is ACTIVE\n", bus)

	sub := str(c.call("CreateSubscriber", cbor.Map{
		"Name": cbor.String("big-orders"), "EventBusArn": cbor.String(bus),
		"InvokeConfiguration": cbor.Map{"RoleArn": cbor.String("arn:aws:iam::123456789012:role/EventBridgeV2Invoke"), "TargetArn": cbor.String(queueArn)},
		"FilterConfiguration": cbor.Map{"Filters": cbor.List{cbor.Map{"Pattern": cbor.String(`{"total":[{"exists":true}],"size":["big"]}`), "Scope": cbor.String("DATA")}}},
	})["SubscriberArn"])
	fmt.Printf("subscriber %s delivers big orders to %s\n", sub, queueName)

	put := c.call("PutEvents", cbor.Map{"EventBusArn": cbor.String(bus), "Entries": cbor.List{
		cbor.Map{"Source": cbor.String("com.example.shop"), "DetailType": cbor.String("OrderPlaced"), "Detail": cbor.String(`{"size":"big","total":1200}`)},
		cbor.Map{"Source": cbor.String("com.example.shop"), "DetailType": cbor.String("OrderPlaced"), "Detail": cbor.String(`{"size":"small","total":12}`)},
	}})
	for _, e := range put["Entries"].(cbor.List) {
		entry := e.(cbor.Map)
		fmt.Printf("  event %s #%s %s\n", str(entry["EventId"]), str(entry["SequenceNumber"]), str(entry["SuccessCode"]))
	}

	msgs, err := q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: created.QueueUrl, MaxNumberOfMessages: 10})
	if err != nil {
		exitf("receive: %v", err)
	}
	if len(msgs.Messages) != 1 {
		exitf("expected one delivered event, got %d", len(msgs.Messages))
	}
	fmt.Printf("queue received: %s\n", aws.ToString(msgs.Messages[0].Body))

	c.call("DeleteSubscriber", cbor.Map{"SubscriberArn": cbor.String(sub)})
	c.call("DeleteEventBus", cbor.Map{"EventBusArn": cbor.String(bus)})
	// ponytail: the queue stays; its name is unique per run.
	fmt.Println("cleaned up")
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
