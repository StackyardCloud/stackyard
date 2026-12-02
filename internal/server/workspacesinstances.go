package server

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
	"github.com/stackyard/stackyard/internal/services/ec2"
)

// Amazon WorkSpaces Instances: rpc-v2-cbor and awsJson1_0 (cbor_rpc.go),
// target prefix EUCMIFrontendAPIService, signed workspaces-instances.
//
// A workspace instance is a managed instance in the EC2 store: creating one
// launches it (RunInstances), deleting one terminates it, and an instance
// terminated through EC2 shows as DEALLOCATED. Provision states move on by
// themselves: ALLOCATING -> ALLOCATED, DEALLOCATING -> DEALLOCATED; a launch
// EC2 refuses leaves ERROR_ALLOCATING with the EC2 error. Volumes are EC2
// volumes, attached to the instance's EC2 instance.
//
// Lock order: EC2 calls are made with wsiStore.mu released (the EC2 store
// takes its own lock); the two locks are never held together.

const (
	// ponytail: per-account caps on live instances, and on how long
	// deallocated ones stay readable.
	wsiMaxInstances  = 20
	wsiDeallocTTL    = 10 * time.Minute
	wsiModifyWindow  = 6 * time.Hour // EBS: one modification per volume per 6 hours
	wsiMaxModRecords = 4096
	wsiInstanceTag   = "workspaces-instances:workspace-instance-id"
)

var wsiAPI = &cborAPI{
	service: "EUCMIFrontendAPIService", namespace: "com.amazonaws.workspacesinstances", signing: "workspaces-instances",
	host: "workspaces-instances.", messageKey: "Message", invalid: wsiInvalid, model: awsmodels.WorkspacesInstancesModel,
}

func init() {
	wsiAPI.handlers = map[string]cborHandler{
		"AssociateVolume":         (*Server).wsiAssociateVolume,
		"CreateVolume":            (*Server).wsiCreateVolume,
		"CreateWorkspaceInstance": (*Server).wsiCreateInstance,
		"DeleteVolume":            (*Server).wsiDeleteVolume,
		"DeleteWorkspaceInstance": (*Server).wsiDeleteInstance,
		"DisassociateVolume":      (*Server).wsiDisassociateVolume,
		"GetWorkspaceInstance":    (*Server).wsiGetInstance,
		"ListInstanceTypes":       (*Server).wsiListInstanceTypes,
		"ListRegions":             (*Server).wsiListRegions,
		"ListTagsForResource":     (*Server).wsiListTags,
		"ListWorkspaceInstances":  (*Server).wsiListInstances,
		"ModifyVolume":            (*Server).wsiModifyVolume,
		"TagResource":             (*Server).wsiTagResource,
		"UntagResource":           (*Server).wsiUntagResource,
	}
}

func (s *Server) handleWorkspacesInstancesRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, wsiAPI)
}

func wsiInvalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "ValidationException", "%s", msg).with("Reason", "FIELD_VALIDATION_FAILED")
}

func wsiResourceErr(status int, code, resourceType, id, format string, args ...any) *cborErr {
	return cborErrorf(status, code, format, args...).with("ResourceId", id).with("ResourceType", resourceType)
}

func wsiNotFound(resourceType, id string) *cborErr {
	return wsiResourceErr(http.StatusNotFound, "ResourceNotFoundException", resourceType, id, "%s %s was not found", resourceType, id)
}

func wsiConflict(resourceType, id, format string, args ...any) *cborErr {
	return wsiResourceErr(http.StatusConflict, "ConflictException", resourceType, id, format, args...)
}

// wsiEC2Err maps an EC2 store error for a volume call.
func wsiEC2Err(err error, volumeID string) *cborErr {
	switch {
	case errors.Is(err, ec2.ErrNotFound):
		return wsiNotFound("volume", volumeID)
	case errors.Is(err, ec2.ErrConflict):
		return wsiConflict("volume", volumeID, "volume %s is not in a state that allows this change", volumeID)
	}
	return wsiInvalid("volume " + volumeID + ": " + err.Error())
}

// ---- catalogs ----

type wsiInstanceType struct {
	name      string
	dedicated bool
}

var wsiInstanceTypes = []wsiInstanceType{
	{"c5.large", true}, {"c5.xlarge", true}, {"g4dn.xlarge", false}, {"g4dn.2xlarge", false},
	{"m5.large", true}, {"m5.xlarge", true}, {"m5.2xlarge", true}, {"r5.large", false},
	{"t3.large", false}, {"t3.medium", false}, {"t3.xlarge", false},
}

var wsiPlatforms = []string{"Windows", "Windows BYOL", "Linux/UNIX", "Ubuntu Pro Linux", "Red Hat Enterprise Linux", "Red Hat BYOL Linux", "SUSE Linux"}

func (it wsiInstanceType) configurations() []map[string]any {
	tenancies := []string{"SHARED"}
	if it.dedicated {
		tenancies = append(tenancies, "DEDICATED")
	}
	var out []map[string]any
	for _, billing := range []string{"HOURLY", "MONTHLY"} {
		for _, platform := range wsiPlatforms {
			// BYOL images run only on dedicated tenancy.
			for _, tenancy := range tenancies {
				if strings.Contains(platform, "BYOL") && tenancy != "DEDICATED" {
					continue
				}
				out = append(out, map[string]any{"BillingMode": billing, "PlatformType": platform, "Tenancy": tenancy})
			}
		}
	}
	return out
}

func wsiKnownType(name string) bool {
	for _, it := range wsiInstanceTypes {
		if it.name == name {
			return true
		}
	}
	return false
}

var wsiRegions = []string{"ap-northeast-1", "ap-southeast-2", "ca-central-1", "eu-central-1", "eu-west-1", "eu-west-2", "us-east-1", "us-west-2"}

// ---- store ----

type wsiInstance struct {
	id, ec2ID, billing  string
	state               string
	settleAt            time.Time // when a transitional state completes
	goneAt              time.Time // when it became DEALLOCATED
	ec2Errors, wsErrors []any
	tags                map[string]string
	created             time.Time
}

type wsiStore struct {
	mu        sync.Mutex
	instances map[string]*wsiInstance
	modified  map[string]time.Time // volume ID -> last ModifyVolume
	tokens    cborTokens
	now       func() time.Time
	step      time.Duration
}

func newWorkspacesInstancesStore() *wsiStore {
	return &wsiStore{instances: map[string]*wsiInstance{}, modified: map[string]time.Time{}, now: time.Now, step: time.Second}
}

func (st *wsiStore) settleLocked() {
	now := st.now()
	for id, in := range st.instances {
		if !in.settleAt.IsZero() && !now.Before(in.settleAt) {
			in.settleAt = time.Time{}
			switch in.state {
			case "ALLOCATING":
				in.state = "ALLOCATED"
			case "DEALLOCATING":
				in.state, in.goneAt = "DEALLOCATED", now
			}
		}
		if in.state == "DEALLOCATED" && now.Sub(in.goneAt) > wsiDeallocTTL {
			delete(st.instances, id)
		}
	}
}

func (st *wsiStore) liveCountLocked() int {
	n := 0
	for _, in := range st.instances {
		if in.state == "ALLOCATING" || in.state == "ALLOCATED" {
			n++
		}
	}
	return n
}

func (st *wsiStore) lookupLocked(id string) (*wsiInstance, *cborErr) {
	in := st.instances[id]
	if in == nil {
		return nil, wsiNotFound("instance", id)
	}
	return in, nil
}

// syncEC2 marks allocated instances whose EC2 instance was terminated (or is
// gone) as deallocated. EC2 is read first, with no WSI lock held.
func (s *Server) wsiSyncEC2() {
	live := map[string]bool{}
	for _, res := range s.ec2.DescribeInstances(nil) {
		for _, inst := range res.Instances {
			live[inst.ID] = inst.StateName != "terminated" && inst.StateName != "shutting-down"
		}
	}
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	for _, in := range st.instances {
		if in.state == "ALLOCATED" && in.ec2ID != "" && !live[in.ec2ID] {
			in.state, in.goneAt = "DEALLOCATED", st.now()
		}
	}
}

func (in *wsiInstance) summary() map[string]any {
	out := map[string]any{"WorkspaceInstanceId": in.id, "ProvisionState": in.state}
	if in.ec2ID != "" {
		out["EC2ManagedInstance"] = map[string]any{"InstanceId": in.ec2ID}
	}
	return out
}

func wsiTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"Key": k, "Value": tags[k]})
	}
	return out
}

// wsiTags reads a Tag list; the model caps it at 50 entries.
func wsiTags(items []any) map[string]string {
	out := make(map[string]string, len(items))
	for _, item := range items {
		if t, ok := item.(map[string]any); ok && cborStr(t, "Key") != "" {
			out[cborStr(t, "Key")] = cborStr(t, "Value")
		}
	}
	return out
}

// wsiSpecTags collects TagSpecifications tags for one resource type.
func wsiSpecTags(spec map[string]any, resourceType string) []ec2.Tag {
	var out []ec2.Tag
	for _, item := range cborList(spec, "TagSpecifications") {
		ts, _ := item.(map[string]any)
		if ts == nil || cborStr(ts, "ResourceType") != resourceType {
			continue
		}
		for k, v := range wsiTags(cborList(ts, "Tags")) {
			out = append(out, ec2.Tag{Key: k, Value: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// ---- workspace instances ----

func (s *Server) wsiCreateInstance(req cborRequest) (map[string]any, *cborErr) {
	mi := cborObj(req.in, "ManagedInstance")
	image := cborStr(mi, "ImageId")
	if image == "" {
		return nil, wsiInvalid("ManagedInstance.ImageId is required")
	}
	instanceType := cborStr(mi, "InstanceType")
	if instanceType == "" {
		instanceType = "t3.medium"
	}
	if !wsiKnownType(instanceType) {
		return nil, wsiInvalid("instance type " + instanceType + " is not supported for WorkSpaces Instances")
	}
	subnet, az := cborStr(mi, "SubnetId"), cborStr(cborObj(mi, "Placement"), "AvailabilityZone")
	var groups []string
	for _, item := range cborList(mi, "NetworkInterfaces") {
		if ni, ok := item.(map[string]any); ok && subnet == "" {
			subnet, groups = cborStr(ni, "SubnetId"), cborStrings(ni, "Groups")
		}
	}
	if g := cborStrings(mi, "SecurityGroupIds"); len(g) > 0 {
		groups = g
	}
	billing := cborStr(cborObj(req.in, "BillingConfiguration"), "BillingMode")
	if billing == "" {
		billing = "HOURLY"
	}
	token := cborStr(req.in, "ClientToken")

	st := s.workspacesInstances
	st.mu.Lock()
	st.settleLocked()
	if id, hit, mismatch := st.tokens.lookup("CreateWorkspaceInstance", token, req.in); mismatch {
		st.mu.Unlock()
		return nil, wsiConflict("instance", token, "ClientToken %s was already used with different parameters", token)
	} else if hit {
		st.mu.Unlock()
		return map[string]any{"WorkspaceInstanceId": id}, nil
	}
	if st.liveCountLocked() >= wsiMaxInstances {
		st.mu.Unlock()
		return nil, cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "an account can have at most %d workspace instances", wsiMaxInstances).
			with("ResourceId", "").with("ResourceType", "instance").with("ServiceCode", "workspaces-instances").with("QuotaCode", "L-WSINST01")
	}
	// Reserve the ID (and the token) before launching, so a retry or the
	// quota can't race the EC2 call.
	id := "wsinst-" + cborRandomID(17)
	in := &wsiInstance{id: id, billing: billing, state: "ALLOCATING", tags: wsiTags(cborList(req.in, "Tags")), created: st.now()}
	st.instances[id] = in
	st.tokens.remember("CreateWorkspaceInstance", token, req.in, id)
	st.mu.Unlock()

	tags := append(wsiSpecTags(mi, "instance"), ec2.Tag{Key: wsiInstanceTag, Value: id})
	res, err := s.ec2.RunInstances(image, instanceType, cborStr(mi, "KeyName"), subnet, az, groups, 1, 1, tags)

	st.mu.Lock()
	defer st.mu.Unlock()
	switch {
	case err != nil:
		code := "InvalidParameterValue"
		if errors.Is(err, ec2.ErrNotFound) {
			code = "InvalidSubnetID.NotFound"
			if len(groups) > 0 {
				code = "InvalidGroup.NotFound"
			}
		}
		in.state, in.settleAt = "ERROR_ALLOCATING", time.Time{}
		in.ec2Errors = []any{map[string]any{"EC2ErrorCode": code, "EC2ExceptionType": "ClientError", "EC2ErrorMessage": "RunInstances: " + err.Error()}}
		in.wsErrors = []any{map[string]any{"ErrorCode": "EC2_LAUNCH_FAILED", "ErrorMessage": "The managed instance couldn't be launched."}}
	case len(res.Instances) == 1:
		in.ec2ID, in.settleAt = res.Instances[0].ID, st.now().Add(st.step)
	}
	return map[string]any{"WorkspaceInstanceId": id}, nil
}

func (s *Server) wsiGetInstance(req cborRequest) (map[string]any, *cborErr) {
	s.wsiSyncEC2()
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	in, err := st.lookupLocked(cborStr(req.in, "WorkspaceInstanceId"))
	if err != nil {
		return nil, err
	}
	out := in.summary()
	out["BillingConfiguration"] = map[string]any{"BillingMode": in.billing}
	out["EC2InstanceErrors"] = append([]any{}, in.ec2Errors...)
	out["WorkspaceInstanceErrors"] = append([]any{}, in.wsErrors...)
	return out, nil
}

func (s *Server) wsiListInstances(req cborRequest) (map[string]any, *cborErr) {
	s.wsiSyncEC2()
	states := cborStrings(req.in, "ProvisionStates")
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	matched := []*wsiInstance{}
	for _, in := range st.instances {
		if len(states) == 0 || slices.Contains(states, in.state) {
			matched = append(matched, in)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
	start, end, next, err := cborPage(cborStr(req.in, "NextToken"), len(matched), cborNum(req.in, "MaxResults", 25), wsiInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, in := range matched[start:end] {
		items = append(items, in.summary())
	}
	return map[string]any{"WorkspaceInstances": items, "NextToken": next}, nil
}

func (s *Server) wsiDeleteInstance(req cborRequest) (map[string]any, *cborErr) {
	id := cborStr(req.in, "WorkspaceInstanceId")
	st := s.workspacesInstances
	st.mu.Lock()
	st.settleLocked()
	in, err := st.lookupLocked(id)
	if err == nil && in.state != "ALLOCATED" && in.state != "ERROR_ALLOCATING" {
		err = wsiConflict("instance", id, "workspace instance %s is %s and can't be deleted", id, in.state)
	}
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	ec2ID := in.ec2ID
	if ec2ID == "" {
		in.state, in.goneAt = "DEALLOCATED", st.now()
	} else {
		in.state, in.settleAt = "DEALLOCATING", st.now().Add(st.step)
	}
	st.mu.Unlock()
	if ec2ID != "" {
		_, _ = s.ec2.TerminateInstances([]string{ec2ID})
	}
	return map[string]any{}, nil
}

func (s *Server) wsiListTags(req cborRequest) (map[string]any, *cborErr) {
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	in, err := st.lookupLocked(cborStr(req.in, "WorkspaceInstanceId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"Tags": wsiTagList(in.tags)}, nil
}

func (s *Server) wsiTagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	in, err := st.lookupLocked(cborStr(req.in, "WorkspaceInstanceId"))
	if err != nil {
		return nil, err
	}
	merged := make(map[string]string, len(in.tags))
	for k, v := range in.tags {
		merged[k] = v
	}
	for k, v := range wsiTags(cborList(req.in, "Tags")) {
		merged[k] = v
	}
	if len(merged) > 50 {
		return nil, wsiInvalid("a workspace instance can have at most 50 tags")
	}
	in.tags = merged
	return map[string]any{}, nil
}

func (s *Server) wsiUntagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.workspacesInstances
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	in, err := st.lookupLocked(cborStr(req.in, "WorkspaceInstanceId"))
	if err != nil {
		return nil, err
	}
	kept := make(map[string]string, len(in.tags))
	for k, v := range in.tags {
		kept[k] = v
	}
	for _, k := range cborStrings(req.in, "TagKeys") {
		delete(kept, k)
	}
	in.tags = kept
	return map[string]any{}, nil
}

// ---- catalogs ----

func (s *Server) wsiListInstanceTypes(req cborRequest) (map[string]any, *cborErr) {
	filter := cborObj(req.in, "InstanceConfigurationFilter")
	matched := []any{}
	for _, it := range wsiInstanceTypes {
		configs := []any{}
		for _, c := range it.configurations() {
			if filter == nil || (c["BillingMode"] == cborStr(filter, "BillingMode") &&
				c["PlatformType"] == cborStr(filter, "PlatformType") && c["Tenancy"] == cborStr(filter, "Tenancy")) {
				configs = append(configs, c)
			}
		}
		if len(configs) > 0 {
			matched = append(matched, map[string]any{"InstanceType": it.name, "SupportedInstanceConfigurations": configs})
		}
	}
	start, end, next, err := cborPage(cborStr(req.in, "NextToken"), len(matched), cborNum(req.in, "MaxResults", 600), wsiInvalid)
	if err != nil {
		return nil, err
	}
	return map[string]any{"InstanceTypes": matched[start:end], "NextToken": next}, nil
}

func (s *Server) wsiListRegions(req cborRequest) (map[string]any, *cborErr) {
	start, end, next, err := cborPage(cborStr(req.in, "NextToken"), len(wsiRegions), cborNum(req.in, "MaxResults", 25), wsiInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, r := range wsiRegions[start:end] {
		items = append(items, map[string]any{"RegionName": r})
	}
	return map[string]any{"Regions": items, "NextToken": next}, nil
}
