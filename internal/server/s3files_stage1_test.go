package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

func s3fCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	return msgREST(t, ts, "s3files", method, path, body)
}

func s3fOK(t *testing.T, ts *httptest.Server, want int, method, path, body string) map[string]any {
	t.Helper()
	status, out := s3fCall(t, ts, method, path, body)
	if status != want {
		t.Fatalf("%s %s: want %d, got %d %v", method, path, want, status, out)
	}
	return out
}

func s3fFail(t *testing.T, ts *httptest.Server, want int, method, path, body string) string {
	t.Helper()
	out := s3fOK(t, ts, want, method, path, body)
	code, _ := out["errorCode"].(string)
	return code
}

func TestS3FilesStage0Routing(t *testing.T) {
	_, ts := newBudTestServer(t)
	model := awsmodels.S3FilesModel()
	if len(s3fOperations) != len(model.Operations) || len(s3fHandlers) != len(s3fOperations) {
		t.Fatalf("catalog %d, model %d, handlers %d", len(s3fOperations), len(model.Operations), len(s3fHandlers))
	}
	for _, op := range s3fOperations {
		if _, ok := model.Operations[op.Name]; !ok || s3fHandlers[op.Name] == nil {
			t.Errorf("%s is not in the model or has no handler", op.Name)
		}
	}
	if out := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/file-systems", ""); out["fileSystems"] == nil {
		t.Fatalf("ListFileSystems: %v", out)
	}
	// S3 keeps path-style buckets named like S3 Files paths.
	resp := signedRequestWithService(t, http.MethodGet, ts.URL+"/file-systems", nil, nil, "s3")
	if body := string(mustBody(t, resp)); !strings.Contains(body, "NoSuchBucket") {
		t.Fatalf("s3 GET /file-systems: %d %s", resp.StatusCode, body)
	}
	resp = signedRequestWithService(t, http.MethodPut, ts.URL+"/access-points", nil, nil, "s3")
	if body := string(mustBody(t, resp)); resp.StatusCode != http.StatusOK || strings.Contains(body, "errorCode") {
		t.Fatalf("s3 CreateBucket access-points: %d %s", resp.StatusCode, body)
	}
	// EFS keeps its versioned paths.
	if status, out := msgREST(t, ts, "elasticfilesystem", http.MethodGet, "/2015-02-01/file-systems", ""); status != http.StatusOK || out["FileSystems"] == nil {
		t.Fatalf("EFS DescribeFileSystems: %d %v", status, out)
	}
	if status, _ := s3fCall(t, ts, http.MethodGet, "/2015-02-01/file-systems", ""); status != http.StatusNotFound {
		t.Fatalf("EFS path signed for s3files: %d", status)
	}
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodGet, "/file-systems?maxResults=101", ""); code != "ValidationException" {
		t.Fatalf("maxResults 101: %s", code)
	}
}

func TestS3FilesStage1FileSystemsMountsAndAccessPoints(t *testing.T) {
	srv, ts := newBudTestServer(t)
	s3fSettle = 0
	t.Cleanup(func() { s3fSettle = 500 * time.Millisecond })
	for _, b := range []string{"s3f-plain", "s3f-versioned"} {
		if _, err := srv.s3.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.s3.SetBucketVersioning("s3f-versioned", "Enabled"); err != nil {
		t.Fatal(err)
	}
	role := `"roleArn":"arn:aws:iam::123456789012:role/r"`
	if code := s3fFail(t, ts, http.StatusNotFound, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::missing",`+role+`}`); code != "ResourceNotFoundException" {
		t.Fatalf("missing bucket: %s", code)
	}
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-plain",`+role+`}`); code != "ValidationException" {
		t.Fatalf("unversioned bucket: %s", code)
	}
	s3fOK(t, ts, http.StatusCreated, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-plain","acceptBucketWarning":true,`+role+`}`)

	// A bucket policy denying the S3 Files principal refuses the create, with
	// the same answer as a missing bucket.
	if _, err := srv.s3.CreateBucket("s3f-denied"); err != nil {
		t.Fatal(err)
	}
	deny := `{"Statement":[{"Effect":"Deny","Principal":{"Service":"s3files.amazonaws.com"},"Action":"s3:ListBucket","Resource":"arn:aws:s3:::s3f-denied"}]}`
	if err := srv.s3.SetBucketPolicy("s3f-denied", deny); err != nil {
		t.Fatal(err)
	}
	missingStatus, missing := s3fCall(t, ts, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-gone","acceptBucketWarning":true,`+role+`}`)
	deniedStatus, denied := s3fCall(t, ts, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-denied","acceptBucketWarning":true,`+role+`}`)
	if deniedStatus != http.StatusNotFound || deniedStatus != missingStatus || denied["errorCode"] != missing["errorCode"] ||
		strings.ReplaceAll(denied["message"].(string), "s3f-denied", "B") != strings.ReplaceAll(missing["message"].(string), "s3f-gone", "B") {
		t.Fatalf("denied bucket %d %v differs from missing bucket %d %v", deniedStatus, denied, missingStatus, missing)
	}
	// A Deny on writes under the prefix refuses it too.
	if _, err := srv.s3.CreateBucket("s3f-readonly"); err != nil {
		t.Fatal(err)
	}
	if err := srv.s3.SetBucketPolicy("s3f-readonly", `{"Statement":[{"Effect":"Deny","Principal":{"Service":"s3files.amazonaws.com"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::s3f-readonly/*"}]}`); err != nil {
		t.Fatal(err)
	}
	if status, out := s3fCall(t, ts, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-readonly","prefix":"p/","acceptBucketWarning":true,`+role+`}`); status != http.StatusNotFound {
		t.Fatalf("write-denied bucket: %d %v", status, out)
	}
	// Object Denies that overlap the served prefix refuse it: bucket/* with
	// an empty prefix, a sub-path of the prefix, and a parent of it. A Deny
	// on a sibling path doesn't.
	for i, c := range []struct {
		deny, prefix string
		refused      bool
	}{
		{"*", "", true},
		{"data/secret/*", "data/", true},
		{"data/*", "data/reports/", true},
		{"data/secret/key.txt", "data/", true},
		{"logs/*", "data/", false},
		{"data/*", "", true},
	} {
		bucket := fmt.Sprintf("s3f-overlap-%d", i)
		if _, err := srv.s3.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		policy := `{"Statement":[{"Effect":"Deny","Principal":{"Service":"s3files.amazonaws.com"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::` + bucket + `/` + c.deny + `"}]}`
		if err := srv.s3.SetBucketPolicy(bucket, policy); err != nil {
			t.Fatal(err)
		}
		status, out := s3fCall(t, ts, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::`+bucket+`","prefix":"`+c.prefix+`","acceptBucketWarning":true,`+role+`}`)
		if refused := status == http.StatusNotFound; refused != c.refused {
			t.Fatalf("Deny %s serving %q: %d %v", c.deny, c.prefix, status, out)
		}
	}
	// Denies with a wildcard in the bucket segment refuse too.
	for i, res := range []string{"arn:aws:s3:::s3f-wildcard-b*", "arn:aws:s3:::*data*", "*"} {
		bucket := fmt.Sprintf("s3f-wildcard-b%d", i)
		if _, err := srv.s3.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		policy := `{"Statement":[{"Effect":"Deny","Principal":{"Service":"s3files.amazonaws.com"},"Action":"s3:PutObject","Resource":"` + res + `"}]}`
		if err := srv.s3.SetBucketPolicy(bucket, policy); err != nil {
			t.Fatal(err)
		}
		if status, out := s3fCall(t, ts, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::`+bucket+`","prefix":"data/","acceptBucketWarning":true,`+role+`}`); status != http.StatusNotFound {
			t.Fatalf("Deny %s: %d %v", res, status, out)
		}
	}
	fs := s3fOK(t, ts, http.StatusCreated, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-versioned","prefix":"data/","clientToken":"t1",`+role+`,"tags":[{"key":"Name","value":"shared"}]}`)
	id := fs["fileSystemId"].(string)
	if fs["name"] != "shared" || fs["status"] != "available" || fs["ownerId"] != s3fAccount {
		t.Fatalf("CreateFileSystem: %v", fs)
	}
	if again := s3fOK(t, ts, http.StatusCreated, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-versioned","prefix":"data/","clientToken":"t1",`+role+`}`); again["fileSystemId"] != id {
		t.Fatalf("client token: %v", again)
	}
	if code := s3fFail(t, ts, http.StatusConflict, http.MethodPut, "/file-systems", `{"bucket":"arn:aws:s3:::s3f-versioned","prefix":"data/",`+role+`}`); code != "ConflictException" {
		t.Fatalf("same bucket and prefix: %s", code)
	}
	if list := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/file-systems?bucket=arn%3Aaws%3As3%3A%3A%3As3f-versioned", "")["fileSystems"].([]any); len(list) != 1 {
		t.Fatalf("ListFileSystems by bucket: %v", list)
	}
	// Get by ARN too.
	s3fOK(t, ts, http.StatusOK, http.MethodGet, "/file-systems/"+strings.ReplaceAll(fs["fileSystemArn"].(string), "/", "%2F"), "")

	// Policy and synchronization configuration.
	s3fFail(t, ts, http.StatusNotFound, http.MethodGet, "/file-systems/"+id+"/policy", "")
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/file-systems/"+id+"/policy", `{"policy":"not json"}`); code != "ValidationException" {
		t.Fatalf("bad policy: %s", code)
	}
	s3fOK(t, ts, http.StatusOK, http.MethodPut, "/file-systems/"+id+"/policy", `{"policy":"{\"Statement\":[]}"}`)
	if p := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/file-systems/"+id+"/policy", ""); p["policy"] != `{"Statement":[]}` {
		t.Fatalf("policy: %v", p)
	}
	s3fOK(t, ts, http.StatusNoContent, http.MethodDelete, "/file-systems/"+id+"/policy", "")
	sync := `{"importDataRules":[{"prefix":"","trigger":"ON_FILE_ACCESS","sizeLessThan":10}],"expirationDataRules":[{"daysAfterLastAccess":7}]`
	s3fOK(t, ts, http.StatusOK, http.MethodPut, "/file-systems/"+id+"/synchronization-configuration", sync+`,"latestVersionNumber":0}`)
	if code := s3fFail(t, ts, http.StatusConflict, http.MethodPut, "/file-systems/"+id+"/synchronization-configuration", sync+`,"latestVersionNumber":0}`); code != "ConflictException" {
		t.Fatalf("stale version: %s", code)
	}
	if cfg := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/file-systems/"+id+"/synchronization-configuration", ""); cfg["latestVersionNumber"] != float64(1) {
		t.Fatalf("sync config: %v", cfg)
	}

	// Mount targets live in EC2 subnets and security groups.
	vpc, _ := srv.ec2.CreateVpc("10.50.0.0/16", nil)
	subA, _ := srv.ec2.CreateSubnet(vpc.ID, "10.50.1.0/24", "us-east-1a", nil)
	subA2, _ := srv.ec2.CreateSubnet(vpc.ID, "10.50.2.0/24", "us-east-1a", nil)
	sg, _ := srv.ec2.CreateSecurityGroup("s3f", "s3f", vpc.ID, nil)
	other, _ := srv.ec2.CreateVpc("10.60.0.0/16", nil)
	otherSG, _ := srv.ec2.CreateSecurityGroup("s3f-other", "x", other.ID, nil)
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/mount-targets", `{"fileSystemId":"`+id+`","subnetId":"subnet-00000000deadbeef"}`); code != "ValidationException" {
		t.Fatalf("unknown subnet: %s", code)
	}
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/mount-targets", `{"fileSystemId":"`+id+`","subnetId":"`+subA.ID+`","securityGroups":["`+otherSG.ID+`"]}`); code != "ValidationException" {
		t.Fatalf("group from another VPC: %s", code)
	}
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/mount-targets", `{"fileSystemId":"`+id+`","subnetId":"`+subA.ID+`","ipv4Address":"10.99.0.5"}`); code != "ValidationException" {
		t.Fatalf("address outside the subnet: %s", code)
	}
	mt := s3fOK(t, ts, http.StatusOK, http.MethodPut, "/mount-targets", `{"fileSystemId":"`+id+`","subnetId":"`+subA.ID+`","securityGroups":["`+sg.ID+`"],"ipv4Address":"10.50.1.20"}`)
	if mt["vpcId"] != vpc.ID || mt["availabilityZoneId"] != "use1-az1" || mt["ipv4Address"] != "10.50.1.20" {
		t.Fatalf("CreateMountTarget: %v", mt)
	}
	if code := s3fFail(t, ts, http.StatusConflict, http.MethodPut, "/mount-targets", `{"fileSystemId":"`+id+`","subnetId":"`+subA2.ID+`"}`); code != "ConflictException" {
		t.Fatalf("second mount target in one AZ: %s", code)
	}
	mtID := mt["mountTargetId"].(string)
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/mount-targets/"+mtID, `{"securityGroups":["`+otherSG.ID+`"]}`); code != "ValidationException" {
		t.Fatalf("update with a foreign group: %s", code)
	}
	s3fOK(t, ts, http.StatusOK, http.MethodPut, "/mount-targets/"+mtID, `{"securityGroups":["`+sg.ID+`"]}`)

	// Access points; list mount targets by access point.
	if code := s3fFail(t, ts, http.StatusBadRequest, http.MethodPut, "/access-points", `{"fileSystemId":"`+id+`","rootDirectory":{"path":"/a/../b"}}`); code != "ValidationException" {
		t.Fatalf("dot path: %s", code)
	}
	ap := s3fOK(t, ts, http.StatusOK, http.MethodPut, "/access-points", `{"fileSystemId":"`+id+`","posixUser":{"uid":1000,"gid":1000},"rootDirectory":{"path":"/home"},"tags":[{"key":"Name","value":"home"}]}`)
	apID := ap["accessPointId"].(string)
	if ap["name"] != "home" || !strings.HasPrefix(ap["accessPointArn"].(string), fs["fileSystemArn"].(string)+"/access-point/fsap-") {
		t.Fatalf("CreateAccessPoint: %v", ap)
	}
	if list := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/mount-targets?accessPointId="+apID, "")["mountTargets"].([]any); len(list) != 1 {
		t.Fatalf("mount targets by access point: %v", list)
	}
	s3fOK(t, ts, http.StatusOK, http.MethodPost, "/resource-tags/"+apID, `{"tags":[{"key":"env","value":"dev"}]}`)
	if tags := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/resource-tags/"+apID, "")["tags"].([]any); len(tags) != 2 {
		t.Fatalf("access point tags: %v", tags)
	}
	s3fOK(t, ts, http.StatusOK, http.MethodDelete, "/resource-tags/"+id+"?tagKeys=Name", "")
	if got := s3fOK(t, ts, http.StatusOK, http.MethodGet, "/file-systems/"+id, ""); got["name"] != "" && got["name"] != nil {
		t.Fatalf("name after untag: %v", got)
	}

	// Deleting needs forceDelete while mount targets and access points exist.
	if code := s3fFail(t, ts, http.StatusConflict, http.MethodDelete, "/file-systems/"+id, ""); code != "ConflictException" {
		t.Fatalf("delete busy file system: %s", code)
	}
	s3fOK(t, ts, http.StatusNoContent, http.MethodDelete, "/file-systems/"+id+"?forceDelete=true", "")
	s3fFail(t, ts, http.StatusNotFound, http.MethodGet, "/mount-targets/"+mtID, "")
	s3fFail(t, ts, http.StatusNotFound, http.MethodGet, "/access-points/"+apID, "")
}

// An Allow grants a prefix only when it covers all of it; callers that need
// an Allow (unsigned, private bucket) aren't let in by a partial grant.
func TestS3FilesStage1PrefixAllowCoverage(t *testing.T) {
	srv, _ := newBudTestServer(t)
	if _, err := srv.s3.CreateBucket("s3f-allow"); err != nil {
		t.Fatal(err)
	}
	anonymous := s3Caller{requester: "anonymous"}
	allow := func(res string) {
		policy := `{"Statement":[{"Effect":"Allow","Principal":{"Service":"s3files.amazonaws.com"},"Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::s3f-allow/` + res + `"}]}`
		if err := srv.s3.SetBucketPolicy("s3f-allow", policy); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		res, prefix string
		want        bool
	}{
		{"data/a*", "data/", false},
		{"data/?", "data/", false},
		{"data/*.csv", "data/", false},
		{"data/*", "data/", true},
		{"data/*", "data/reports/", true},
		{"*", "", true},
		{"data/*", "", false},
	} {
		allow(c.res)
		if got := serviceS3AllowsPrefix(srv.s3, anonymous, s3fPrincipal, "s3f-allow", c.prefix, "s3:PutObject"); got != c.want {
			t.Errorf("Allow %s serving %q: got %v, want %v", c.res, c.prefix, got, c.want)
		}
	}
	// Signed callers keep the default allow when no statement applies.
	if !serviceS3AllowsPrefix(srv.s3, s3Caller{requester: "AKID", signed: true}, s3fPrincipal, "s3f-allow", "logs/", "s3:GetObject") {
		t.Fatalf("signed caller refused without a Deny")
	}
}
