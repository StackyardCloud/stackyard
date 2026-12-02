package server

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWorkspacesInstancesStage1InstanceLifecycle(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	// CBOR input with a tag-1 timestamp (SpotMarketOptions.ValidUntilUtc).
	validUntil := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	out := cborOK(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{
		"ClientToken": "tok-1",
		"ManagedInstance": map[string]any{
			"ImageId": "ami-0123456789abcdef0", "InstanceType": "m5.large",
			"InstanceMarketOptions": map[string]any{"MarketType": "spot", "SpotOptions": map[string]any{"ValidUntilUtc": validUntil}},
			"TagSpecifications":     []any{map[string]any{"ResourceType": "instance", "Tags": []any{map[string]any{"Key": "team", "Value": "euc"}}}},
		},
		"Tags": []any{map[string]any{"Key": "owner", "Value": "alice"}},
	})
	id, _ := out["WorkspaceInstanceId"].(string)
	if !strings.HasPrefix(id, "wsinst-") {
		t.Fatalf("create: %v", out)
	}
	// Token replay returns the same instance.
	again := cborOK(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{
		"ClientToken": "tok-1",
		"ManagedInstance": map[string]any{
			"ImageId": "ami-0123456789abcdef0", "InstanceType": "m5.large",
			"InstanceMarketOptions": map[string]any{"MarketType": "spot", "SpotOptions": map[string]any{"ValidUntilUtc": validUntil}},
			"TagSpecifications":     []any{map[string]any{"ResourceType": "instance", "Tags": []any{map[string]any{"Key": "team", "Value": "euc"}}}},
		},
		"Tags": []any{map[string]any{"Key": "owner", "Value": "alice"}},
	})
	if again["WorkspaceInstanceId"] != id {
		t.Fatalf("replay: %v", again)
	}

	got := cborJSONOK(t, ts, wsiAPI, "GetWorkspaceInstance", `{"WorkspaceInstanceId":"`+id+`"}`)
	ec2ID, _ := got["EC2ManagedInstance"].(map[string]any)["InstanceId"].(string)
	if got["ProvisionState"] != "ALLOCATED" || got["BillingConfiguration"].(map[string]any)["BillingMode"] != "HOURLY" || ec2ID == "" {
		t.Fatalf("get: %v", got)
	}
	// The instance is real in the EC2 store, tagged with its workspace instance.
	res := srv.ec2.DescribeInstances([]string{ec2ID})
	if len(res) != 1 || res[0].Instances[0].Tags[wsiInstanceTag] != id || res[0].Instances[0].Tags["team"] != "euc" || res[0].Instances[0].InstanceType != "m5.large" {
		t.Fatalf("ec2 instance: %+v", res)
	}

	// Tags.
	cborOK(t, ts, wsiAPI, "TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "env", "Value": "dev"}}})
	cborOK(t, ts, wsiAPI, "UntagResource", map[string]any{"WorkspaceInstanceId": id, "TagKeys": []any{"owner"}})
	if tags := cborOK(t, ts, wsiAPI, "ListTagsForResource", map[string]any{"WorkspaceInstanceId": id})["Tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Key"] != "env" {
		t.Fatalf("tags: %v", tags)
	}

	// Terminated through EC2: the workspace instance is deallocated.
	if _, err := srv.ec2.TerminateInstances([]string{ec2ID}); err != nil {
		t.Fatal(err)
	}
	if got := cborOK(t, ts, wsiAPI, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}); got["ProvisionState"] != "DEALLOCATED" {
		t.Fatalf("after ec2 terminate: %v", got)
	}
	if name, out := cborFail(t, ts, wsiAPI, "DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}, http.StatusConflict); name != "ConflictException" || out["ResourceId"] != id || out["ResourceType"] != "instance" {
		t.Fatalf("delete deallocated: %s %v", name, out)
	}

	// Deleting terminates the EC2 instance.
	id2 := cborOK(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"ImageId": "ami-0123456789abcdef0"}})["WorkspaceInstanceId"].(string)
	ec2ID2 := cborOK(t, ts, wsiAPI, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id2})["EC2ManagedInstance"].(map[string]any)["InstanceId"].(string)
	cborOK(t, ts, wsiAPI, "DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id2})
	if st := srv.ec2.DescribeInstances([]string{ec2ID2})[0].Instances[0].StateName; st != "terminated" {
		t.Fatalf("ec2 after delete: %s", st)
	}
	if out := cborOK(t, ts, wsiAPI, "ListWorkspaceInstances", map[string]any{"ProvisionStates": []any{"DEALLOCATED"}}); len(out["WorkspaceInstances"].([]any)) != 2 {
		t.Fatalf("list deallocated: %v", out)
	}

	// A launch EC2 refuses leaves ERROR_ALLOCATING with the EC2 error.
	id3 := cborOK(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"ImageId": "ami-0123456789abcdef0", "SubnetId": "subnet-missing"}})["WorkspaceInstanceId"].(string)
	got = cborOK(t, ts, wsiAPI, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id3})
	if got["ProvisionState"] != "ERROR_ALLOCATING" || got["EC2InstanceErrors"].([]any)[0].(map[string]any)["EC2ErrorCode"] != "InvalidSubnetID.NotFound" {
		t.Fatalf("failed launch: %v", got)
	}

	// Validation errors carry a Reason; missing resources their ID and type.
	if name, out := cborFail(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"InstanceType": "t3.medium"}}, http.StatusBadRequest); name != "ValidationException" || out["Reason"] != "FIELD_VALIDATION_FAILED" || !strings.Contains(out["Message"].(string), "ImageId") {
		t.Fatalf("no image: %s %v", name, out)
	}
	if name, _ := cborFail(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"ImageId": "ami-1", "InstanceType": "x9.huge"}}, http.StatusBadRequest); name != "ValidationException" {
		t.Fatalf("unknown type: %s", name)
	}
	if name, out := cborFail(t, ts, wsiAPI, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": "wsinst-0000000000000000"}, http.StatusNotFound); name != "ResourceNotFoundException" || out["ResourceType"] != "instance" {
		t.Fatalf("missing: %s %v", name, out)
	}
}

func TestWorkspacesInstancesStage1Volumes(t *testing.T) {
	srv, ts := newCBORTestServer(t)
	inst := cborOK(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"ImageId": "ami-0123456789abcdef0"}})["WorkspaceInstanceId"].(string)
	ec2ID := cborOK(t, ts, wsiAPI, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": inst})["EC2ManagedInstance"].(map[string]any)["InstanceId"].(string)

	vol := cborOK(t, ts, wsiAPI, "CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a", "SizeInGB": int64(20), "VolumeType": "gp3", "Iops": int64(4000),
		"TagSpecifications": []any{map[string]any{"ResourceType": "volume", "Tags": []any{map[string]any{"Key": "team", "Value": "euc"}}}}})["VolumeId"].(string)
	v := srv.ec2.DescribeVolumes([]string{vol})
	if len(v) != 1 || v[0].SizeGiB != 20 || v[0].Iops != 4000 || v[0].Tags["team"] != "euc" {
		t.Fatalf("ec2 volume: %+v", v)
	}
	for name, in := range map[string]map[string]any{
		"no size or snapshot":   {"AvailabilityZone": "us-east-1a"},
		"io on gp2":             {"AvailabilityZone": "us-east-1a", "SizeInGB": int64(20), "VolumeType": "gp2", "Iops": int64(3000)},
		"st1 too small":         {"AvailabilityZone": "us-east-1a", "SizeInGB": int64(20), "VolumeType": "st1"},
		"kms without encrypted": {"AvailabilityZone": "us-east-1a", "SizeInGB": int64(20), "KmsKeyId": "alias/x"},
	} {
		if code, _ := cborFail(t, ts, wsiAPI, "CreateVolume", in, http.StatusBadRequest); code != "ValidationException" {
			t.Fatalf("%s: %s", name, code)
		}
	}

	cborOK(t, ts, wsiAPI, "AssociateVolume", map[string]any{"WorkspaceInstanceId": inst, "VolumeId": vol, "Device": "/dev/sdf"})
	if att := srv.ec2.DescribeVolumes([]string{vol})[0].Attachments; len(att) != 1 || att[0].InstanceID != ec2ID {
		t.Fatalf("attachment: %+v", att)
	}
	if code, out := cborFail(t, ts, wsiAPI, "DeleteVolume", map[string]any{"VolumeId": vol}, http.StatusConflict); code != "ConflictException" || out["ResourceId"] != vol {
		t.Fatalf("delete attached: %s %v", code, out)
	}
	cborOK(t, ts, wsiAPI, "DisassociateVolume", map[string]any{"WorkspaceInstanceId": inst, "VolumeId": vol, "DisassociateMode": "FORCE"})

	mod := cborOK(t, ts, wsiAPI, "ModifyVolume", map[string]any{"VolumeId": vol, "SizeInGB": int64(40), "VolumeType": "io2", "Iops": int64(5000)})
	if mod["TargetSize"] != int64(40) || mod["TargetVolumeType"] != "io2" || mod["TargetIops"] != int64(5000) {
		t.Fatalf("modify: %v", mod)
	}
	if code, _ := cborFail(t, ts, wsiAPI, "ModifyVolume", map[string]any{"VolumeId": vol, "SizeInGB": int64(50)}, http.StatusTooManyRequests); code != "VolumeModificationRateExceededException" {
		t.Fatalf("second modify: %s", code)
	}
	if code, _ := cborFail(t, ts, wsiAPI, "ModifyVolume", map[string]any{"VolumeId": "vol-missing"}, http.StatusNotFound); code != "ResourceNotFoundException" {
		t.Fatalf("modify missing: %s", code)
	}
	cborOK(t, ts, wsiAPI, "DeleteVolume", map[string]any{"VolumeId": vol})
	if len(srv.ec2.DescribeVolumes([]string{vol})) != 0 {
		t.Fatal("volume still in EC2")
	}

	// Volumes need an allocated instance.
	cborOK(t, ts, wsiAPI, "DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": inst})
	vol2 := cborOK(t, ts, wsiAPI, "CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a", "SizeInGB": int64(8)})["VolumeId"].(string)
	if code, _ := cborFail(t, ts, wsiAPI, "AssociateVolume", map[string]any{"WorkspaceInstanceId": inst, "VolumeId": vol2, "Device": "/dev/sdf"}, http.StatusConflict); code != "ConflictException" {
		t.Fatalf("associate to deallocated: %s", code)
	}
}

func TestWorkspacesInstancesStage1CatalogsAndQuota(t *testing.T) {
	_, ts := newCBORTestServer(t)
	all := cborOK(t, ts, wsiAPI, "ListInstanceTypes", map[string]any{})["InstanceTypes"].([]any)
	byol := cborOK(t, ts, wsiAPI, "ListInstanceTypes", map[string]any{"InstanceConfigurationFilter": map[string]any{
		"BillingMode": "MONTHLY", "PlatformType": "Windows BYOL", "Tenancy": "DEDICATED"}})["InstanceTypes"].([]any)
	if len(all) != len(wsiInstanceTypes) || len(byol) == 0 || len(byol) >= len(all) {
		t.Fatalf("instance types: %d all, %d byol", len(all), len(byol))
	}
	page := cborOK(t, ts, wsiAPI, "ListRegions", map[string]any{"MaxResults": int64(5)})
	if len(page["Regions"].([]any)) != 5 || page["NextToken"] != "5" {
		t.Fatalf("regions: %v", page)
	}
	for i := 0; i < wsiMaxInstances; i++ {
		cborOK(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"ImageId": "ami-0123456789abcdef0"}})
	}
	code, out := cborFail(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{"ImageId": "ami-0123456789abcdef0"}}, http.StatusPaymentRequired)
	if code != "ServiceQuotaExceededException" || out["QuotaCode"] == nil || out["ServiceCode"] != "workspaces-instances" {
		t.Fatalf("quota: %s %v", code, out)
	}
	if code, _ := cborFail(t, ts, wsiAPI, "CreateWorkspaceInstance", map[string]any{"ClientToken": "tok", "ManagedInstance": map[string]any{"ImageId": "ami-1"}}, http.StatusPaymentRequired); code != "ServiceQuotaExceededException" {
		t.Fatalf("quota with token: %s", code)
	}
}
