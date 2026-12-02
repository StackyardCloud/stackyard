package server

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Outbound Campaigns state, shared by the v1 and v2 APIs (one store each).
// Campaigns belong to an Amazon Connect instance whose contact flows and
// queues they reference; the Connect store is always read with this store's
// lock released. An instance must be onboarded (StartInstanceOnboardingJob)
// before campaigns are created on it, and the job must have SUCCEEDED before
// a campaign starts.

const (
	ccmpMaxCampaigns    = 500
	ccmpMaxInstances    = 100
	ccmpMaxRequests     = 1000 // dial/outbound requests remembered per campaign
	ccmpMaxIntegrations = 20
	ccmpOnboardDelay    = 500 * time.Millisecond
)

type ccmpCampaign struct {
	id, arn, name, instance string
	doc                     map[string]any // the campaign's settings, model-conformed
	state                   string
	tags                    map[string]string
	requests                map[string]string // clientToken -> request id
	modified                time.Time
	size                    int // encoded bytes of doc, counted in ccmpStore.bytes
}

type ccmpInstanceConfig struct {
	encryption   map[string]any
	jobStatus    string // IN_PROGRESS, SUCCEEDED, FAILED or "" when the job was deleted
	jobStarted   time.Time
	integrations map[string]map[string]any // kind/arn -> union value
	commLimits   map[string]any
}

type ccmpStore struct {
	mu        sync.Mutex
	v2        bool
	api       *ccmpAPI
	connect   *connectStore
	campaigns map[string]*ccmpCampaign
	instances map[string]*ccmpInstanceConfig
	bytes     int
}

func newCcmpStore(v2 bool, api *ccmpAPI, connect *connectStore) *ccmpStore {
	return &ccmpStore{v2: v2, api: api, connect: connect,
		campaigns: map[string]*ccmpCampaign{}, instances: map[string]*ccmpInstanceConfig{}}
}

func (st *ccmpStore) notFound(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func (st *ccmpStore) badState(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusConflict, "InvalidStateException", format, args...)
}

func ccmpCampaignStateErr(c *ccmpCampaign, action string) *ccmpErr {
	e := ccmpNewErr(http.StatusConflict, "InvalidCampaignStateException", "cannot %s a campaign in state %s", action, c.state)
	e.extra = map[string]any{"state": c.state}
	return e
}

// ccmpLastSegment turns an ARN (or a plain id) into the trailing id.
func ccmpLastSegment(v string) string {
	if i := strings.LastIndex(v, "/"); i >= 0 {
		return v[i+1:]
	}
	return v
}

// connectRefs checks the Connect instance and, when set, a contact flow and
// queue on it. It takes only the Connect store's lock.
func (st *ccmpStore) connectRefs(instance, flow, queue string) *ccmpErr {
	st.connect.mu.Lock()
	defer st.connect.mu.Unlock()
	if st.connect.instances[instance] == nil {
		return st.notFound("Amazon Connect instance %s not found", instance)
	}
	if flow != "" && st.connect.contactFlows[connectResourceKey(instance, ccmpLastSegment(flow))] == nil {
		return st.notFound("contact flow %s not found in instance %s", flow, instance)
	}
	if queue != "" && st.connect.queues[connectResourceKey(instance, ccmpLastSegment(queue))] == nil {
		return st.notFound("queue %s not found in instance %s", queue, instance)
	}
	return nil
}

// jobStatusLocked moves a finished onboarding job to SUCCEEDED.
func (cfg *ccmpInstanceConfig) jobStatusLocked(now time.Time) string {
	if cfg.jobStatus == "IN_PROGRESS" && now.Sub(cfg.jobStarted) >= ccmpOnboardDelay {
		cfg.jobStatus = "SUCCEEDED"
	}
	return cfg.jobStatus
}

func (st *ccmpStore) campaignLocked(id string) (*ccmpCampaign, *ccmpErr) {
	c := st.campaigns[id]
	if c == nil {
		return nil, st.notFound("campaign %s not found", id)
	}
	return c, nil
}

// ---- campaigns ----

// createCampaign stores a campaign whose settings are doc. flow and queue are
// the Connect references doc makes.
func (st *ccmpStore) createCampaign(in, doc map[string]any, flow, queue string) (map[string]any, *ccmpErr) {
	instance := ccmpStr(in, "connectInstanceId")
	if err := st.connectRefs(instance, flow, queue); err != nil {
		return nil, err
	}
	tags, terr := ccmpTagsFrom(st.api, ccmpMap(in, "tags"))
	if terr != nil {
		return nil, terr
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.instances[instance] == nil {
		return nil, st.notFound("instance %s has not been onboarded to outbound campaigns", instance)
	}
	if len(st.campaigns) >= ccmpMaxCampaigns {
		return nil, ccmpNewErr(http.StatusPaymentRequired, "ServiceQuotaExceededException", "at most %d campaigns", ccmpMaxCampaigns)
	}
	size := ccmpJSONSize(doc)
	if err := ccmpBudget(st.api, st.bytes, 0, size); err != nil {
		return nil, err
	}
	id := uuid.NewString()
	st.bytes += size
	c := &ccmpCampaign{size: size,
		id: id, arn: "arn:aws:connect-campaigns:" + ccmpRegion + ":" + ccmpAccount + ":campaign/" + id,
		name: ccmpStr(in, "name"), instance: instance, doc: doc, state: "Initialized",
		tags: tags, requests: map[string]string{}, modified: time.Now().UTC(),
	}
	st.campaigns[id] = c
	return map[string]any{"id": id, "arn": c.arn, "tags": ccmpTagsOut(tags)}, nil
}

func (st *ccmpStore) describeLocked(c *ccmpCampaign) map[string]any {
	out := ccmpCopyMap(c.doc)
	out["id"], out["arn"], out["name"], out["connectInstanceId"] = c.id, c.arn, c.name, c.instance
	out["tags"] = ccmpTagsOut(c.tags)
	if st.v2 {
		out["lastModifiedTime"] = ccmpTime(c.modified)
	}
	return out
}

func (st *ccmpStore) describeCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(ccmpStr(in, "id"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"campaign": st.describeLocked(c)}, nil
}

func (st *ccmpStore) deleteCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(ccmpStr(in, "id"))
	if err != nil {
		return nil, err
	}
	st.dropLocked(c)
	return map[string]any{}, nil
}

func (st *ccmpStore) listCampaigns(in map[string]any) (map[string]any, *ccmpErr) {
	instance := ""
	if f := ccmpMap(ccmpMap(in, "filters"), "instanceIdFilter"); f != nil {
		instance = ccmpStr(f, "value")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var match []*ccmpCampaign
	for _, id := range ccmpSortedKeys(st.campaigns) {
		if c := st.campaigns[id]; instance == "" || c.instance == instance {
			match = append(match, c)
		}
	}
	start, end, next, err := ccmpPage(st.api, ccmpStr(in, "nextToken"), ccmpInt(in, "maxResults", 50), len(match))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, c := range match[start:end] {
		item := map[string]any{"id": c.id, "arn": c.arn, "name": c.name, "connectInstanceId": c.instance}
		if st.v2 {
			subtypes := []any{}
			for _, k := range ccmpSortedKeys(ccmpMap(c.doc, "channelSubtypeConfig")) {
				subtypes = append(subtypes, ccmp2Subtype(k))
			}
			item["channelSubtypes"] = subtypes
			item["lastModifiedTime"] = ccmpTime(c.modified)
			for _, k := range []string{"type", "schedule", "entryLimitsConfig", "connectCampaignFlowArn"} {
				if v, ok := c.doc[k]; ok {
					item[k] = ccmpCopy(v)
				}
			}
		}
		items = append(items, item)
	}
	out := map[string]any{"campaignSummaryList": items}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// updateDoc replaces (or with nil, removes) one settings key.
func (st *ccmpStore) updateDoc(id, key string, value any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(id)
	if err != nil {
		return nil, err
	}
	doc := ccmpCopyMap(c.doc)
	if value == nil {
		delete(doc, key)
	} else {
		doc[key] = ccmpCopy(value)
	}
	if err := st.setDocLocked(c, doc); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// setDocLocked replaces a campaign's settings within the size budget.
func (st *ccmpStore) setDocLocked(c *ccmpCampaign, doc map[string]any) *ccmpErr {
	size := ccmpJSONSize(doc)
	if err := ccmpBudget(st.api, st.bytes, c.size, size); err != nil {
		return err
	}
	st.bytes += size - c.size
	c.doc, c.size, c.modified = doc, size, time.Now().UTC()
	return nil
}

func (st *ccmpStore) dropLocked(c *ccmpCampaign) {
	st.bytes -= c.size
	delete(st.campaigns, c.id)
}

func (st *ccmpStore) updateCampaignName(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(ccmpStr(in, "id"))
	if err != nil {
		return nil, err
	}
	c.name, c.modified = ccmpStr(in, "name"), time.Now().UTC()
	return map[string]any{}, nil
}

// ---- state transitions ----

var ccmpTransitions = map[string]struct {
	from []string
	to   string
}{
	"start":  {[]string{"Initialized"}, "Running"},
	"pause":  {[]string{"Running"}, "Paused"},
	"resume": {[]string{"Paused"}, "Running"},
	"stop":   {[]string{"Running", "Paused"}, "Stopped"},
}

func (st *ccmpStore) transition(id, action string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(id)
	if err != nil {
		return nil, err
	}
	t := ccmpTransitions[action]
	allowed := false
	for _, from := range t.from {
		allowed = allowed || c.state == from
	}
	if !allowed {
		return nil, ccmpCampaignStateErr(c, action)
	}
	if action == "start" {
		cfg := st.instances[c.instance]
		if cfg == nil || cfg.jobStatusLocked(time.Now()) != "SUCCEEDED" {
			return nil, st.badState("instance %s has not finished onboarding", c.instance)
		}
	}
	c.state, c.modified = t.to, time.Now().UTC()
	return map[string]any{}, nil
}

func (st *ccmpStore) startCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	return st.transition(ccmpStr(in, "id"), "start")
}

func (st *ccmpStore) pauseCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	return st.transition(ccmpStr(in, "id"), "pause")
}

func (st *ccmpStore) resumeCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	return st.transition(ccmpStr(in, "id"), "resume")
}

func (st *ccmpStore) stopCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	return st.transition(ccmpStr(in, "id"), "stop")
}

func (st *ccmpStore) getCampaignState(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(ccmpStr(in, "id"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"state": c.state}, nil
}

func (st *ccmpStore) getCampaignStateBatch(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	ok, failed := []any{}, []any{}
	for _, raw := range ccmpList(in, "campaignIds") {
		id, _ := raw.(string)
		if c := st.campaigns[id]; c != nil {
			ok = append(ok, map[string]any{"campaignId": id, "state": c.state})
		} else {
			failed = append(failed, map[string]any{"campaignId": id, "failureCode": "ResourceNotFound"})
		}
	}
	return map[string]any{"successfulRequests": ok, "failedRequests": failed}, nil
}

// ---- dial / outbound requests ----

// ccmpParseTime reads a timestamp sent as epoch seconds or ISO 8601.
func ccmpParseTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case float64:
		return time.Unix(int64(t), 0), true
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700"} {
			if p, err := time.Parse(layout, t); err == nil {
				return p, true
			}
		}
	}
	return time.Time{}, false
}

// putRequests accepts a batch of dial (v1) or outbound (v2) requests for a
// running campaign. check returns a failure code for a request it refuses.
func (st *ccmpStore) putRequests(id string, list []any, check func(c *ccmpCampaign, req map[string]any) string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(id)
	if err != nil {
		return nil, err
	}
	if c.state != "Running" {
		return nil, ccmpCampaignStateErr(c, "send requests to")
	}
	now := time.Now()
	ok, failed := []any{}, []any{}
	for _, raw := range list {
		req, _ := raw.(map[string]any)
		token := ccmpStr(req, "clientToken")
		if prev, seen := c.requests[token]; seen {
			ok = append(ok, map[string]any{"clientToken": token, "id": prev})
			continue
		}
		code := ""
		if exp, has := req["expirationTime"]; has {
			if t, parsed := ccmpParseTime(exp); !parsed || !t.After(now) {
				code = "InvalidInput"
			}
		}
		if code == "" && check != nil {
			code = check(c, req)
		}
		if code == "" && len(c.requests) >= ccmpMaxRequests {
			code = "BufferLimitExceeded"
			if !st.v2 {
				code = "RequestThrottled"
			}
		}
		if code != "" {
			failed = append(failed, map[string]any{"clientToken": token, "failureCode": code})
			continue
		}
		rid := uuid.NewString()
		c.requests[token] = rid
		ok = append(ok, map[string]any{"clientToken": token, "id": rid})
	}
	return map[string]any{"successfulRequests": ok, "failedRequests": failed}, nil
}

// ---- tags ----

func (st *ccmpStore) campaignByArnLocked(arn string) (*ccmpCampaign, *ccmpErr) {
	for _, c := range st.campaigns {
		if c.arn == arn {
			return c, nil
		}
	}
	return nil, st.notFound("resource %s not found", arn)
}

func (st *ccmpStore) listTags(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignByArnLocked(ccmpStr(in, "arn"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"tags": ccmpTagsOut(c.tags)}, nil
}

func (st *ccmpStore) tagResource(in map[string]any) (map[string]any, *ccmpErr) {
	add, terr := ccmpTagsFrom(st.api, ccmpMap(in, "tags"))
	if terr != nil {
		return nil, terr
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignByArnLocked(ccmpStr(in, "arn"))
	if err != nil {
		return nil, err
	}
	merged, merr := ccmpMergeTags(st.api, c.tags, add)
	if merr != nil {
		return nil, merr
	}
	c.tags = merged
	return map[string]any{}, nil
}

func (st *ccmpStore) untagResource(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignByArnLocked(ccmpStr(in, "arn"))
	if err != nil {
		return nil, err
	}
	c.tags = ccmpWithoutTags(c.tags, ccmpList(in, "tagKeys"))
	return map[string]any{}, nil
}

// ---- instance onboarding ----

func (st *ccmpStore) startInstanceOnboardingJob(in map[string]any) (map[string]any, *ccmpErr) {
	instance := ccmpStr(in, "connectInstanceId")
	enc := ccmpMap(in, "encryptionConfig")
	if enc["enabled"] == true && (ccmpStr(enc, "encryptionType") != "KMS" || ccmpStr(enc, "keyArn") == "") {
		return nil, st.api.invalid("encryption needs encryptionType KMS and a keyArn")
	}
	if err := st.connectRefs(instance, "", ""); err != nil {
		return nil, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	cfg := st.instances[instance]
	if cfg == nil {
		if len(st.instances) >= ccmpMaxInstances {
			return nil, ccmpNewErr(http.StatusPaymentRequired, "ServiceQuotaExceededException", "at most %d onboarded instances", ccmpMaxInstances)
		}
		cfg = &ccmpInstanceConfig{integrations: map[string]map[string]any{}}
		st.instances[instance] = cfg
	}
	if cfg.jobStatusLocked(now) == "" || cfg.jobStatus == "FAILED" {
		cfg.jobStatus, cfg.jobStarted = "IN_PROGRESS", now
	}
	cfg.encryption = ccmpCopyMap(enc)
	return map[string]any{"connectInstanceOnboardingJobStatus": map[string]any{"connectInstanceId": instance, "status": cfg.jobStatus}}, nil
}

func (st *ccmpStore) getInstanceOnboardingJobStatus(in map[string]any) (map[string]any, *ccmpErr) {
	instance := ccmpStr(in, "connectInstanceId")
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg := st.instances[instance]
	if cfg == nil || cfg.jobStatusLocked(time.Now()) == "" {
		return nil, st.notFound("no onboarding job for instance %s", instance)
	}
	return map[string]any{"connectInstanceOnboardingJobStatus": map[string]any{"connectInstanceId": instance, "status": cfg.jobStatus}}, nil
}

func (st *ccmpStore) deleteInstanceOnboardingJob(in map[string]any) (map[string]any, *ccmpErr) {
	instance := ccmpStr(in, "connectInstanceId")
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg := st.instances[instance]
	if cfg == nil || cfg.jobStatusLocked(time.Now()) == "" {
		return nil, st.notFound("no onboarding job for instance %s", instance)
	}
	if cfg.jobStatus == "IN_PROGRESS" {
		return nil, st.badState("the onboarding job for instance %s is still in progress", instance)
	}
	cfg.jobStatus = ""
	return map[string]any{}, nil
}

func (st *ccmpStore) getConnectInstanceConfig(in map[string]any) (map[string]any, *ccmpErr) {
	instance := ccmpStr(in, "connectInstanceId")
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg := st.instances[instance]
	if cfg == nil {
		return nil, st.notFound("instance %s has not been onboarded to outbound campaigns", instance)
	}
	return map[string]any{"connectInstanceConfig": map[string]any{
		"connectInstanceId":    instance,
		"serviceLinkedRoleArn": "arn:aws:iam::" + ccmpAccount + ":role/aws-service-role/connect-campaigns.amazonaws.com/AWSServiceRoleForConnectCampaigns",
		"encryptionConfig":     ccmpCopyMap(cfg.encryption),
	}}, nil
}

// deleteConnectInstanceConfig offboards an instance. v1 refuses while
// campaigns exist; v2 deletes them with DELETE_ALL and keeps them otherwise.
func (st *ccmpStore) deleteConnectInstanceConfig(in map[string]any) (map[string]any, *ccmpErr) {
	instance := ccmpStr(in, "connectInstanceId")
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.instances[instance] == nil {
		return nil, st.notFound("instance %s has not been onboarded to outbound campaigns", instance)
	}
	deleteAll := ccmpStr(in, "campaignDeletionPolicy") == "DELETE_ALL"
	for _, c := range st.campaigns {
		if c.instance != instance {
			continue
		}
		if !st.v2 {
			return nil, st.badState("instance %s still has campaigns", instance)
		}
		if deleteAll {
			st.dropLocked(c)
		}
	}
	delete(st.instances, instance)
	return map[string]any{}, nil
}
