package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const bdarTestProfile = "arn:aws:bedrock:us-east-1:123456789012:data-automation-profile/us.data-automation-v1"

func TestBedrockDataAutomationRuntimeAsync(t *testing.T) {
	for _, tc := range svcAuthzCases(bdaServicePrincipal) {
		t.Run(tc.name, func(t *testing.T) {
			srv, ts := bdaTestServer(t)
			svcAuthzBucket(t, srv, "bdar", tc.principal)
			if _, err := srv.s3.PutObject("bdar", "in/invoice.txt", "text/plain", []byte("INVOICE\nvendor_name: Acme Corp\ntotal: 1,250.00\n"), nil, "", ""); err != nil {
				t.Fatal(err)
			}
			bp := bdaTestBlueprint(t, ts, "invoice")
			p := bdaTestProject(t, ts, "async", "ASYNC", bp)
			sync := bdaTestProject(t, ts, "sync", "SYNC", bp)
			req := `{"inputConfiguration":{"s3Uri":"s3://bdar/in/invoice.txt"},"outputConfiguration":{"s3Uri":"s3://bdar/out"},` +
				`"dataAutomationConfiguration":{"dataAutomationProjectArn":"%s"},"dataAutomationProfileArn":"` + bdarTestProfile + `","clientToken":"token-%s","tags":[{"key":"env","value":"dev"}]}`
			if status, out := jsonCall(t, ts, bdarTargetPrefix+"InvokeDataAutomationAsync", "bedrock", strings.Replace(strings.Replace(req, "%s", sync, 1), "%s", "a", 1)); status != http.StatusBadRequest || out["__type"] != "ValidationException" {
				t.Fatalf("sync project used async: %d %v", status, out)
			}
			body := strings.Replace(strings.Replace(req, "%s", p, 1), "%s", tc.name[:2], 1)
			status, out := jsonCall(t, ts, bdarTargetPrefix+"InvokeDataAutomationAsync", "bedrock", body)
			if status != http.StatusOK {
				t.Fatalf("invoke: %d %v", status, out)
			}
			inv := fcStr(out, "invocationArn")
			if _, again := jsonCall(t, ts, bdarTargetPrefix+"InvokeDataAutomationAsync", "bedrock", body); again["invocationArn"] != inv {
				t.Fatalf("client token: %v", again)
			}
			var statuses []string
			var last map[string]any
			for i := 0; i < 3; i++ {
				_, last = jsonCall(t, ts, bdarTargetPrefix+"GetDataAutomationStatus", "bedrock", `{"invocationArn":"`+inv+`"}`)
				statuses = append(statuses, fcStr(last, "status"))
			}
			id := inv[strings.LastIndex(inv, "/")+1:]
			custom, cerr := srv.s3.GetObject("bdar", "out/"+id+"/0/custom_output/0/result.json")
			if tc.principal != "" {
				if strings.Join(statuses, ",") != "InProgress,ClientError,ClientError" || cerr == nil || !strings.Contains(fcStr(last, "errorMessage"), "access denied") {
					t.Fatalf("denied: %v %v", statuses, last)
				}
				return
			}
			if strings.Join(statuses, ",") != "InProgress,Success,Success" || cerr != nil {
				t.Fatalf("statuses %v %v %v", statuses, last, cerr)
			}
			if got := fcStr(fcObj(last, "outputConfiguration"), "s3Uri"); got != "s3://bdar/out/"+id+"/job_metadata.json" {
				t.Fatalf("metadata uri %s", got)
			}
			result := map[string]any{}
			_ = json.Unmarshal(custom.Body, &result)
			inf := fcObj(result, "inference_result")
			if inf["vendor_name"] != "Acme Corp" || inf["total"] != 1250.0 || inf["due"] != nil {
				t.Fatalf("custom output: %s", custom.Body)
			}
			std, _ := srv.s3.GetObject("bdar", "out/"+id+"/0/standard_output/0/result.json")
			if !strings.Contains(string(std.Body), `"word_count":6`) {
				t.Fatalf("standard output: %s", std.Body)
			}
			if _, tags := jsonCall(t, ts, bdarTargetPrefix+"ListTagsForResource", "bedrock", `{"resourceARN":"`+inv+`"}`); len(tags["tags"].([]any)) != 1 {
				t.Fatalf("tags: %v", tags)
			}
			jsonCall(t, ts, bdarTargetPrefix+"UntagResource", "bedrock", `{"resourceARN":"`+inv+`","tagKeys":["env"]}`)
			if _, tags := jsonCall(t, ts, bdarTargetPrefix+"ListTagsForResource", "bedrock", `{"resourceARN":"`+inv+`"}`); len(tags["tags"].([]any)) != 0 {
				t.Fatalf("untag: %v", tags)
			}

			// The sync API answers inline from bytes or S3.
			inline := base64.StdEncoding.EncodeToString([]byte("vendor_name: Inline Ltd\n"))
			status, out = jsonCall(t, ts, bdarTargetPrefix+"InvokeDataAutomation", "bedrock", `{"inputConfiguration":{"bytes":"`+inline+`"},`+
				`"dataAutomationConfiguration":{"dataAutomationProjectArn":"`+sync+`"},"dataAutomationProfileArn":"`+bdarTestProfile+`"}`)
			segs := fcObjList(out["outputSegments"])
			if status != http.StatusOK || out["semanticModality"] != "DOCUMENT" || len(segs) != 1 || segs[0]["customOutputStatus"] != "MATCH" ||
				!strings.Contains(fcStr(segs[0], "customOutput"), "Inline Ltd") {
				t.Fatalf("sync: %d %v", status, out)
			}
		})
	}
}

// A policy that denies Bedrock only reading the input fails the invocation
// even though its output could be written.
func TestBedrockDataAutomationRuntimeReadDenied(t *testing.T) {
	srv, ts := bdaTestServer(t)
	svcAuthzBucket(t, srv, "bdar-ro", "", "in/doc.txt")
	policy := `{"Statement":[{"Effect":"Deny","Principal":{"Service":"` + bdaServicePrincipal + `"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::bdar-ro/in/*"}]}`
	if err := srv.s3.SetBucketPolicy("bdar-ro", policy); err != nil {
		t.Fatal(err)
	}
	p := bdaTestProject(t, ts, "ro", "ASYNC", bdaTestBlueprint(t, ts, "ro"))
	_, out := jsonCall(t, ts, bdarTargetPrefix+"InvokeDataAutomationAsync", "bedrock", `{"inputConfiguration":{"s3Uri":"s3://bdar-ro/in/doc.txt"},`+
		`"outputConfiguration":{"s3Uri":"s3://bdar-ro/out/"},"dataAutomationConfiguration":{"dataAutomationProjectArn":"`+p+`"},"dataAutomationProfileArn":"`+bdarTestProfile+`"}`)
	inv := fcStr(out, "invocationArn")
	var last map[string]any
	for i := 0; i < 2; i++ {
		_, last = jsonCall(t, ts, bdarTargetPrefix+"GetDataAutomationStatus", "bedrock", `{"invocationArn":"`+inv+`"}`)
	}
	if last["status"] != "ClientError" || !strings.Contains(fcStr(last, "errorMessage"), "access denied reading") {
		t.Fatalf("read denied: %v", last)
	}
	if objs, _ := srv.s3.ListObjects("bdar-ro", "out/"); len(objs) != 0 {
		t.Fatalf("output written despite the failed read: %v", objs)
	}
}
