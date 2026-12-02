package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	ggv1TestThing = "arn:aws:iot:us-east-1:123456789012:thing/core1"
	ggv1TestCert  = "arn:aws:iot:us-east-1:123456789012:cert/abc123"
)

func ggv1TestServer(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	srv, ts := newConnectTestServer(t)
	srv.iam.getOrCreateRole("gg-role")
	return srv, ts, "arn:aws:iam::123456789012:role/gg-role"
}

// ggv1Wait polls path until field reaches want.
func ggv1Wait(t *testing.T, ts *httptest.Server, path, field, want string) {
	t.Helper()
	got := ""
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if got, _ = ggv1OK(t, ts, http.MethodGet, path, "")[field].(string); got == want {
			return
		}
	}
	t.Fatalf("%s: %s stayed %q, want %q", path, field, got, want)
}

// ggv1TestGroup creates a core definition and a group whose initial version
// uses it, and returns the group ID and version.
func ggv1TestGroup(t *testing.T, ts *httptest.Server) (string, string) {
	t.Helper()
	core := ggv1OK(t, ts, http.MethodPost, "/greengrass/definition/cores", fmt.Sprintf(
		`{"Name":"cores","InitialVersion":{"Cores":[{"Id":"c1","ThingArn":%q,"CertificateArn":%q,"SyncShadow":true}]}}`, ggv1TestThing, ggv1TestCert))
	group := ggv1OK(t, ts, http.MethodPost, "/greengrass/groups", fmt.Sprintf(
		`{"Name":"plant","tags":{"env":"test"},"InitialVersion":{"CoreDefinitionVersionArn":%q}}`, core["LatestVersionArn"]))
	return group["Id"].(string), group["LatestVersion"].(string)
}

func TestGreengrassStage1GroupsAndDefinitions(t *testing.T) {
	srv, ts, _ := ggv1TestServer(t)
	gid, gver := ggv1TestGroup(t, ts)

	got := ggv1OK(t, ts, http.MethodGet, "/greengrass/groups/"+gid, "")
	if got["Name"] != "plant" || got["LatestVersion"] != gver || ccmpMap(got, "tags")["env"] != "test" {
		t.Fatalf("GetGroup: %v", got)
	}
	ver := ggv1OK(t, ts, http.MethodGet, "/greengrass/groups/"+gid+"/versions/"+gver, "")
	if !strings.Contains(ccmpStr(ccmpMap(ver, "Definition"), "CoreDefinitionVersionArn"), "/definition/cores/") {
		t.Fatalf("GetGroupVersion: %v", ver)
	}
	ggv1OK(t, ts, http.MethodPut, "/greengrass/groups/"+gid, `{"Name":"renamed"}`)
	if got := ggv1OK(t, ts, http.MethodGet, "/greengrass/groups", ""); len(ccmpList(got, "Groups")) != 1 {
		t.Fatalf("ListGroups: %v", got)
	}

	// Validation: unknown definition versions, bad ARNs, duplicate IDs.
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/groups/"+gid+"/versions",
		`{"CoreDefinitionVersionArn":"`+ggv1ARNPrefix+`definition/cores/x/versions/y"}`, http.StatusBadRequest)
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/definition/devices",
		`{"InitialVersion":{"Devices":[{"Id":"d","ThingArn":"not-an-arn","CertificateArn":"`+ggv1TestCert+`"}]}}`, http.StatusBadRequest)
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/definition/loggers",
		`{"InitialVersion":{"Loggers":[{"Id":"l","Component":"Lambda","Level":"INFO","Type":"AWSCloudWatch"},{"Id":"l","Component":"GreengrassSystem","Level":"INFO","Type":"AWSCloudWatch"}]}}`, http.StatusBadRequest)
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/groups", `{}`, http.StatusBadRequest)
	ggv1Fail(t, ts, http.MethodGet, "/greengrass/groups?MaxResults=x", "", http.StatusBadRequest)

	// Function definitions name existing, qualified Lambda functions.
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/definition/functions",
		`{"InitialVersion":{"Functions":[{"Id":"f","FunctionArn":"arn:aws:lambda:us-east-1:123456789012:function:nope:1"}]}}`, http.StatusBadRequest)
	if _, err := srv.lambda.CreateFunction("ggfn", "arn:aws:iam::123456789012:role/gg-role", "index.handler", "python3.12", "", 3, 128, []byte("code"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.lambda.PublishVersion("ggfn", ""); err != nil {
		t.Fatal(err)
	}
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/definition/functions",
		`{"InitialVersion":{"Functions":[{"Id":"f","FunctionArn":"arn:aws:lambda:us-east-1:123456789012:function:ggfn:$LATEST"}]}}`, http.StatusBadRequest)
	fn := ggv1OK(t, ts, http.MethodPost, "/greengrass/definition/functions",
		`{"InitialVersion":{"Functions":[{"Id":"f","FunctionArn":"arn:aws:lambda:us-east-1:123456789012:function:ggfn:1","FunctionConfiguration":{"MemorySize":16384,"Timeout":3}}]}}`)
	fid := fn["Id"].(string)
	fv := ggv1OK(t, ts, http.MethodPost, "/greengrass/definition/functions/"+fid+"/versions", `{"Functions":[]}`)
	if got := ggv1OK(t, ts, http.MethodGet, "/greengrass/definition/functions/"+fid+"/versions", ""); len(ccmpList(got, "Versions")) != 2 {
		t.Fatalf("ListFunctionDefinitionVersions: %v", got)
	}
	if got := ggv1OK(t, ts, http.MethodGet, "/greengrass/definition/functions/"+fid, ""); got["LatestVersion"] != fv["Version"] {
		t.Fatalf("GetFunctionDefinition: %v", got)
	}
	ggv1OK(t, ts, http.MethodDelete, "/greengrass/definition/functions/"+fid, "")
	ggv1Fail(t, ts, http.MethodGet, "/greengrass/definition/functions/"+fid, "", http.StatusNotFound)
	// A definition ID is not a group ID.
	ggv1Fail(t, ts, http.MethodGet, "/greengrass/groups/"+fid, "", http.StatusNotFound)

	// Tags.
	arn := url.PathEscape(got["Arn"].(string))
	ggv1OK(t, ts, http.MethodPost, "/tags/"+arn, `{"tags":{"team":"a"}}`)
	ggv1OK(t, ts, http.MethodDelete, "/tags/"+arn+"?tagKeys=env", "")
	if tags := ccmpMap(ggv1OK(t, ts, http.MethodGet, "/tags/"+arn, ""), "tags"); tags["team"] != "a" || tags["env"] != nil {
		t.Fatalf("tags: %v", tags)
	}
	ggv1Fail(t, ts, http.MethodPost, "/tags/"+arn, `{"tags":{"aws:x":"y"}}`, http.StatusBadRequest)
}

func TestGreengrassStage1DeploymentsAndReset(t *testing.T) {
	_, ts, _ := ggv1TestServer(t)
	gid, gver := ggv1TestGroup(t, ts)
	base := "/greengrass/groups/" + gid + "/deployments"

	ggv1Fail(t, ts, http.MethodPost, base, `{"DeploymentType":"NewDeployment","GroupVersionId":"nope"}`, http.StatusBadRequest)
	ggv1Fail(t, ts, http.MethodPost, base+"/$reset", `{}`, http.StatusBadRequest) // never deployed
	dep := ggv1OK(t, ts, http.MethodPost, base, `{"DeploymentType":"NewDeployment","GroupVersionId":"`+gver+`"}`)
	status := base + "/" + dep["DeploymentId"].(string) + "/status"
	if got := ggv1OK(t, ts, http.MethodGet, status, ""); got["DeploymentStatus"] != "Building" {
		t.Fatalf("new deployment: %v", got)
	}
	ggv1Wait(t, ts, status, "DeploymentStatus", "Success")

	// A deployed group can't be deleted until it is reset.
	ggv1Fail(t, ts, http.MethodDelete, "/greengrass/groups/"+gid, "", http.StatusBadRequest)
	redo := ggv1OK(t, ts, http.MethodPost, base, `{"DeploymentType":"Redeployment","DeploymentId":"`+dep["DeploymentId"].(string)+`"}`)
	reset := ggv1OK(t, ts, http.MethodPost, base+"/$reset", `{}`)
	if got := ggv1OK(t, ts, http.MethodGet, base+"/"+reset["DeploymentId"].(string)+"/status", ""); got["DeploymentType"] != "ResetDeployment" {
		t.Fatalf("reset: %v", got)
	}
	list := ccmpList(ggv1OK(t, ts, http.MethodGet, base+"?MaxResults=2", ""), "Deployments")
	if len(list) != 2 || list[1].(map[string]any)["DeploymentId"] != redo["DeploymentId"] {
		t.Fatalf("ListDeployments: %v", list)
	}
	ggv1OK(t, ts, http.MethodDelete, "/greengrass/groups/"+gid, "")
}

func TestGreengrassStage1CertificateAuthorityAndRoles(t *testing.T) {
	_, ts, role := ggv1TestServer(t)
	gid, _ := ggv1TestGroup(t, ts)
	g := "/greengrass/groups/" + gid

	ca := ggv1OK(t, ts, http.MethodPost, g+"/certificateauthorities", "")
	caARN := ca["GroupCertificateAuthorityArn"].(string)
	caID := caARN[strings.LastIndexByte(caARN, '/')+1:]
	got := ggv1OK(t, ts, http.MethodGet, g+"/certificateauthorities/"+caID, "")
	pemText, _ := got["PemEncodedCertificate"].(string)
	if !strings.HasPrefix(pemText, "-----BEGIN CERTIFICATE-----") || strings.Contains(fmt.Sprint(got), "PRIVATE KEY") {
		t.Fatalf("GetGroupCertificateAuthority: %v", got)
	}
	if len(ccmpList(ggv1OK(t, ts, http.MethodGet, g+"/certificateauthorities", ""), "GroupCertificateAuthorities")) != 1 {
		t.Fatal("ListGroupCertificateAuthorities")
	}
	cfg := g + "/certificateauthorities/configuration/expiry"
	ggv1Fail(t, ts, http.MethodPut, cfg, `{"CertificateExpiryInMilliseconds":"1000"}`, http.StatusBadRequest)
	ggv1OK(t, ts, http.MethodPut, cfg, `{"CertificateExpiryInMilliseconds":"2592000000"}`)
	if got := ggv1OK(t, ts, http.MethodGet, cfg, ""); got["CertificateExpiryInMilliseconds"] != "2592000000" {
		t.Fatalf("GetGroupCertificateConfiguration: %v", got)
	}

	ggv1Fail(t, ts, http.MethodGet, g+"/role", "", http.StatusNotFound)
	ggv1Fail(t, ts, http.MethodPut, g+"/role", `{"RoleArn":"arn:aws:iam::123456789012:role/missing"}`, http.StatusBadRequest)
	ggv1OK(t, ts, http.MethodPut, g+"/role", `{"RoleArn":"`+role+`"}`)
	if got := ggv1OK(t, ts, http.MethodGet, g+"/role", ""); got["RoleArn"] != role {
		t.Fatalf("GetAssociatedRole: %v", got)
	}
	ggv1OK(t, ts, http.MethodDelete, g+"/role", "")
	ggv1Fail(t, ts, http.MethodDelete, g+"/role", "", http.StatusNotFound)
}

func TestGreengrassStage1RuntimeAndSoftwareUpdate(t *testing.T) {
	srv, ts, role := ggv1TestServer(t)
	path := "/greengrass/things/core1/runtimeconfig"
	ggv1OK(t, ts, http.MethodPut, path, `{"TelemetryConfiguration":{"Telemetry":"Off"}}`)
	got := ccmpMap(ccmpMap(ggv1OK(t, ts, http.MethodGet, path, ""), "RuntimeConfiguration"), "TelemetryConfiguration")
	if got["Telemetry"] != "Off" || got["ConfigurationSyncStatus"] != "OutOfSync" {
		t.Fatalf("runtime config: %v", got)
	}
	ggv1Fail(t, ts, http.MethodPut, path, `{"TelemetryConfiguration":{"Telemetry":"Maybe"}}`, http.StatusBadRequest)

	body := `{"S3UrlSignerRole":%q,"SoftwareToUpdate":"core","UpdateTargets":[%q],"UpdateTargetsArchitecture":"x86_64","UpdateTargetsOperatingSystem":"ubuntu"}`
	ggv1Fail(t, ts, http.MethodPost, "/greengrass/updates", fmt.Sprintf(body, role, "core1"), http.StatusBadRequest)
	job := ggv1OK(t, ts, http.MethodPost, "/greengrass/updates", fmt.Sprintf(body, role, ggv1TestThing))
	if jobs := srv.iot.jobsForThing("core1"); len(jobs) != 1 || jobs[0].ID != job["IotJobId"] {
		t.Fatalf("IoT job not recorded: %v %v", jobs, job)
	}
}

// Bulk deployments read their input as the caller and
// greengrass.amazonaws.com; a refused input file answers like a missing one.
func TestGreengrassStage1BulkDeployments(t *testing.T) {
	srv, ts, role := ggv1TestServer(t)
	gid, gver := ggv1TestGroup(t, ts)
	input := fmt.Sprintf("{\"GroupId\":%q,\"GroupVersionId\":%q,\"DeploymentType\":\"NewDeployment\"}\n{\"GroupId\":\"missing\"}\nnot json\n", gid, gver)
	start := func(bucket string) (int, map[string]any) {
		return ggv1Do(t, ts, http.MethodPost, "/greengrass/bulk/deployments",
			fmt.Sprintf(`{"ExecutionRoleArn":%q,"InputFileUri":"s3://%s/in.jsonl"}`, role, bucket))
	}

	missingStatus, missing := start("gg-none")
	for _, tc := range svcAuthzCases(ggv1Principal)[1:] {
		bucket := "gg-deny-" + strings.ReplaceAll(tc.name, " ", "-")
		svcAuthzBucket(t, srv, bucket, tc.principal)
		if _, err := srv.s3.PutObject(bucket, "in.jsonl", "application/json", []byte(input), nil, "", ""); err != nil {
			t.Fatal(err)
		}
		status, out := start(bucket)
		if status != http.StatusBadRequest || status != missingStatus ||
			strings.Replace(out["Message"].(string), bucket, "gg-none", 1) != missing["Message"] {
			t.Fatalf("%s: %d %v, missing file gave %d %v", tc.name, status, out, missingStatus, missing)
		}
	}

	if _, err := srv.s3.CreateBucket("gg-in"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.s3.PutObject("gg-in", "in.jsonl", "application/json", []byte(input), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	status, out := start("gg-in")
	if status != http.StatusOK {
		t.Fatalf("StartBulkDeployment: %d %v", status, out)
	}
	id := out["BulkDeploymentId"].(string)
	base := "/greengrass/bulk/deployments/" + id
	ggv1Wait(t, ts, base+"/status", "BulkDeploymentStatus", "Completed")
	metrics := ccmpMap(ggv1OK(t, ts, http.MethodGet, base+"/status", ""), "BulkDeploymentMetrics")
	if metrics["RecordsProcessed"] != float64(3) || metrics["InvalidInputRecords"] != float64(2) {
		t.Fatalf("metrics: %v", metrics)
	}
	reports := ccmpList(ggv1OK(t, ts, http.MethodGet, base+"/detailed-reports", ""), "Deployments")
	if len(reports) != 2 || reports[0].(map[string]any)["DeploymentStatus"] != "Success" {
		t.Fatalf("reports: %v", reports)
	}
	if obj, err := srv.s3.GetObject("gg-in", "in.jsonl."+id+".report.json"); err != nil || !strings.Contains(string(obj.Body), gid) {
		t.Fatalf("report object: %v", err)
	}
	ggv1Fail(t, ts, http.MethodPut, base+"/$stop", "", http.StatusBadRequest) // already completed
	if len(ccmpList(ggv1OK(t, ts, http.MethodGet, "/greengrass/bulk/deployments", ""), "BulkDeployments")) != 1 {
		t.Fatal("ListBulkDeployments")
	}

	_, out = start("gg-in")
	stop := "/greengrass/bulk/deployments/" + out["BulkDeploymentId"].(string)
	ggv1OK(t, ts, http.MethodPut, stop+"/$stop", "")
	ggv1Wait(t, ts, stop+"/status", "BulkDeploymentStatus", "Stopped")
}
