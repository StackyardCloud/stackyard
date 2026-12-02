package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Connect Outbound Campaigns V2: REST JSON signed "connect-campaigns"
// like v1, so this router claims only /v2/ paths and v1 keeps the rest. Both
// share connectcampaigns_store.go (one store each). V2 campaigns carry
// per-channel settings (telephony, SMS, email, WhatsApp), schedules, entry
// and communication limits, communication hours and a source; instances carry
// integrations and communication limits.

var ccmp2API = &ccmpAPI{
	signing: "connect-campaigns", badRequest: "ValidationException",
	model: awsmodels.ConnectCampaignsV2Model, ops: connectCampaignsV2Operations,
}

var ccmp2Handlers = map[string]ccmpHandler{
	"CreateCampaign":                     (*ccmpStore).ccmp2CreateCampaign,
	"DeleteCampaign":                     (*ccmpStore).deleteCampaign,
	"DeleteCampaignChannelSubtypeConfig": (*ccmpStore).ccmp2DeleteChannelSubtypeConfig,
	"DeleteCampaignCommunicationLimits":  ccmp2DocDeleter("communicationLimitsOverride"),
	"DeleteCampaignCommunicationTime":    (*ccmpStore).ccmp2DeleteCommunicationTime,
	"DeleteCampaignEntryLimits":          ccmp2DocDeleter("entryLimitsConfig"),
	"DeleteConnectInstanceConfig":        (*ccmpStore).deleteConnectInstanceConfig,
	"DeleteConnectInstanceIntegration":   (*ccmpStore).ccmp2DeleteIntegration,
	"DeleteInstanceOnboardingJob":        (*ccmpStore).deleteInstanceOnboardingJob,
	"DescribeCampaign":                   (*ccmpStore).describeCampaign,
	"GetCampaignState":                   (*ccmpStore).getCampaignState,
	"GetCampaignStateBatch":              (*ccmpStore).getCampaignStateBatch,
	"GetConnectInstanceConfig":           (*ccmpStore).getConnectInstanceConfig,
	"GetInstanceCommunicationLimits":     (*ccmpStore).ccmp2GetInstanceLimits,
	"GetInstanceOnboardingJobStatus":     (*ccmpStore).getInstanceOnboardingJobStatus,
	"ListCampaigns":                      (*ccmpStore).listCampaigns,
	"ListConnectInstanceIntegrations":    (*ccmpStore).ccmp2ListIntegrations,
	"ListTagsForResource":                (*ccmpStore).listTags,
	"PauseCampaign":                      (*ccmpStore).pauseCampaign,
	"PutConnectInstanceIntegration":      (*ccmpStore).ccmp2PutIntegration,
	"PutInstanceCommunicationLimits":     (*ccmpStore).ccmp2PutInstanceLimits,
	"PutOutboundRequestBatch":            (*ccmpStore).ccmp2PutOutboundRequests,
	"PutProfileOutboundRequestBatch":     (*ccmpStore).ccmp2PutProfileOutboundRequests,
	"ResumeCampaign":                     (*ccmpStore).resumeCampaign,
	"StartCampaign":                      (*ccmpStore).startCampaign,
	"StartInstanceOnboardingJob":         (*ccmpStore).startInstanceOnboardingJob,
	"StopCampaign":                       (*ccmpStore).stopCampaign,
	"TagResource":                        (*ccmpStore).tagResource,
	"UntagResource":                      (*ccmpStore).untagResource,
	"UpdateCampaignChannelSubtypeConfig": (*ccmpStore).ccmp2UpdateChannelSubtypeConfig,
	"UpdateCampaignCommunicationLimits":  ccmp2DocSetter("communicationLimitsOverride"),
	"UpdateCampaignCommunicationTime":    ccmp2DocSetter("communicationTimeConfig"),
	"UpdateCampaignEntryLimits":          ccmp2DocSetter("entryLimitsConfig"),
	"UpdateCampaignFlowAssociation":      ccmp2DocSetter("connectCampaignFlowArn"),
	"UpdateCampaignName":                 (*ccmpStore).updateCampaignName,
	"UpdateCampaignSchedule":             (*ccmpStore).ccmp2UpdateSchedule,
	"UpdateCampaignSource":               (*ccmpStore).ccmp2UpdateSource,
}

func (s *Server) handleConnectCampaignsV2RESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !ccmpClaims(r) || !strings.HasPrefix(rawRequestPath(r), "/v2/") {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > ccmpMaxBody {
		respondCcmpError(w, ccmpNewErr(http.StatusBadRequest, "ValidationException", "request body must declare a Content-Length of at most 1 MiB"))
		return true
	}
	s.ccmpServe(w, r, ccmp2API, ccmp2Handlers, s.connectCampaignsV2)
	return true
}

// ccmpServe and respondCcmpError answer both API versions.

// ccmpServe decodes, dispatches and answers one Outbound Campaigns request.
func (s *Server) ccmpServe(w http.ResponseWriter, r *http.Request, api *ccmpAPI, handlers map[string]ccmpHandler, st *ccmpStore) {
	op, in, cerr := s.ccmpDecode(r, api)
	var out map[string]any
	if cerr == nil {
		out, cerr = handlers[op.Name](st, in)
	}
	if cerr != nil {
		respondCcmpError(w, cerr)
		return
	}
	body, _ := json.Marshal(api.model().Conform(api.model().Operations[op.Name].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func respondCcmpError(w http.ResponseWriter, e *ccmpErr) {
	payload := map[string]any{"message": e.msg, "xAmzErrorType": e.code}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// ccmp2SubtypeKeys maps the ChannelSubtype enum to its config member.
var ccmp2SubtypeKeys = map[string]string{"TELEPHONY": "telephony", "SMS": "sms", "EMAIL": "email", "WHATSAPP": "whatsApp"}

func ccmp2Subtype(member string) string {
	for k, v := range ccmp2SubtypeKeys {
		if v == member {
			return k
		}
	}
	return strings.ToUpper(member)
}

// ccmp2CheckChannels checks each channel's outbound mode union and returns
// the telephony flow and queue that must exist in Connect.
func (st *ccmpStore) ccmp2CheckChannels(cfg map[string]any) (flow, queue string, err *ccmpErr) {
	if len(cfg) == 0 {
		return "", "", st.api.invalid("channelSubtypeConfig must configure at least one channel")
	}
	for name, raw := range cfg {
		ch, _ := raw.(map[string]any)
		mode, _, ok := ccmpUnion(ccmpMap(ch, "outboundMode"))
		if !ok {
			return "", "", st.api.invalid("%s.outboundMode must set exactly one mode", name)
		}
		if name != "telephony" {
			continue
		}
		flow = ccmpStr(ccmpMap(ch, "defaultOutboundConfig"), "connectContactFlowId")
		queue = ccmpStr(ch, "connectQueueId")
		if mode != "agentless" && queue == "" {
			return "", "", st.api.invalid("telephony %s mode needs connectQueueId", mode)
		}
	}
	return flow, queue, nil
}

func (st *ccmpStore) ccmp2CheckSchedule(sched map[string]any) *ccmpErr {
	if sched == nil {
		return nil
	}
	start, ok1 := ccmpParseTime(sched["startTime"])
	end, ok2 := ccmpParseTime(sched["endTime"])
	if !ok1 || !ok2 || !end.After(start) {
		return st.api.invalid("schedule endTime must be after startTime")
	}
	return nil
}

func (st *ccmpStore) ccmp2CheckSource(src map[string]any) *ccmpErr {
	if src == nil {
		return nil
	}
	if len(src) != 1 {
		return st.api.invalid("source must set exactly one member")
	}
	return nil
}

func (st *ccmpStore) ccmp2CreateCampaign(in map[string]any) (map[string]any, *ccmpErr) {
	flow, queue := "", ""
	if cfg := ccmpMap(in, "channelSubtypeConfig"); cfg != nil {
		var err *ccmpErr
		if flow, queue, err = st.ccmp2CheckChannels(cfg); err != nil {
			return nil, err
		}
	}
	if err := st.ccmp2CheckSchedule(ccmpMap(in, "schedule")); err != nil {
		return nil, err
	}
	if err := st.ccmp2CheckSource(ccmpMap(in, "source")); err != nil {
		return nil, err
	}
	doc := ccmpCopyMap(in)
	delete(doc, "name")
	delete(doc, "connectInstanceId")
	delete(doc, "tags")
	return st.createCampaign(in, doc, flow, queue)
}

func ccmp2DocSetter(key string) ccmpHandler {
	return func(st *ccmpStore, in map[string]any) (map[string]any, *ccmpErr) {
		return st.updateDoc(ccmpStr(in, "id"), key, in[key])
	}
}

func ccmp2DocDeleter(key string) ccmpHandler {
	return func(st *ccmpStore, in map[string]any) (map[string]any, *ccmpErr) {
		return st.updateDoc(ccmpStr(in, "id"), key, nil)
	}
}

func (st *ccmpStore) ccmp2UpdateSchedule(in map[string]any) (map[string]any, *ccmpErr) {
	if err := st.ccmp2CheckSchedule(ccmpMap(in, "schedule")); err != nil {
		return nil, err
	}
	return st.updateDoc(ccmpStr(in, "id"), "schedule", in["schedule"])
}

func (st *ccmpStore) ccmp2UpdateSource(in map[string]any) (map[string]any, *ccmpErr) {
	if err := st.ccmp2CheckSource(ccmpMap(in, "source")); err != nil {
		return nil, err
	}
	return st.updateDoc(ccmpStr(in, "id"), "source", in["source"])
}

// campaignInstance returns a campaign's Connect instance.
func (st *ccmpStore) campaignInstance(id string) (string, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(id)
	if err != nil {
		return "", err
	}
	return c.instance, nil
}

func (st *ccmpStore) ccmp2UpdateChannelSubtypeConfig(in map[string]any) (map[string]any, *ccmpErr) {
	cfg := ccmpMap(in, "channelSubtypeConfig")
	flow, queue, err := st.ccmp2CheckChannels(cfg)
	if err != nil {
		return nil, err
	}
	instance, err := st.campaignInstance(ccmpStr(in, "id"))
	if err != nil {
		return nil, err
	}
	if err := st.connectRefs(instance, flow, queue); err != nil {
		return nil, err
	}
	return st.updateDoc(ccmpStr(in, "id"), "channelSubtypeConfig", cfg)
}

// ccmp2DeleteNested removes member from the settings map at key.
func (st *ccmpStore) ccmp2DeleteNested(id, key, member string) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err := st.campaignLocked(id)
	if err != nil {
		return nil, err
	}
	inner := ccmpCopyMap(ccmpMap(c.doc, key))
	if _, ok := inner[member]; !ok {
		return nil, st.notFound("campaign %s has no %s %s", id, key, member)
	}
	delete(inner, member)
	doc := ccmpCopyMap(c.doc)
	doc[key] = inner
	if err := st.setDocLocked(c, doc); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (st *ccmpStore) ccmp2DeleteChannelSubtypeConfig(in map[string]any) (map[string]any, *ccmpErr) {
	return st.ccmp2DeleteNested(ccmpStr(in, "id"), "channelSubtypeConfig", ccmp2SubtypeKeys[ccmpStr(in, "channelSubtype")])
}

func (st *ccmpStore) ccmp2DeleteCommunicationTime(in map[string]any) (map[string]any, *ccmpErr) {
	return st.ccmp2DeleteNested(ccmpStr(in, "id"), "communicationTimeConfig", ccmp2SubtypeKeys[ccmpStr(in, "config")])
}

// ---- outbound requests ----

func (st *ccmpStore) ccmp2PutOutboundRequests(in map[string]any) (map[string]any, *ccmpErr) {
	return st.putRequests(ccmpStr(in, "id"), ccmpList(in, "outboundRequests"), func(c *ccmpCampaign, req map[string]any) string {
		channel, _, ok := ccmpUnion(ccmpMap(req, "channelSubtypeParameters"))
		if !ok || ccmpMap(c.doc, "channelSubtypeConfig")[channel] == nil {
			return "InvalidInput"
		}
		return ""
	})
}

func (st *ccmpStore) ccmp2PutProfileOutboundRequests(in map[string]any) (map[string]any, *ccmpErr) {
	return st.putRequests(ccmpStr(in, "id"), ccmpList(in, "profileOutboundRequests"), func(c *ccmpCampaign, _ map[string]any) string {
		if ccmpMap(ccmpMap(c.doc, "source"), "eventTrigger") == nil {
			return "InvalidInput"
		}
		return ""
	})
}

// ---- instance integrations and limits ----

func ccmp2IntegrationKey(u map[string]any) (string, bool) {
	kind, v, ok := ccmpUnion(u)
	if !ok {
		return "", false
	}
	for _, f := range []string{"domainArn", "knowledgeBaseArn", "functionArn"} {
		if arn := ccmpStr(v, f); arn != "" {
			return kind + "|" + arn, true
		}
	}
	return "", false
}

// onboardedLocked returns an instance's config or ResourceNotFound.
func (st *ccmpStore) onboardedLocked(instance string) (*ccmpInstanceConfig, *ccmpErr) {
	cfg := st.instances[instance]
	if cfg == nil {
		return nil, st.notFound("instance %s has not been onboarded to outbound campaigns", instance)
	}
	return cfg, nil
}

func (st *ccmpStore) ccmp2PutIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	u := ccmpMap(in, "integrationConfig")
	key, ok := ccmp2IntegrationKey(u)
	if !ok {
		return nil, st.api.invalid("integrationConfig must set exactly one integration")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.onboardedLocked(ccmpStr(in, "connectInstanceId"))
	if err != nil {
		return nil, err
	}
	if ccmpJSONSize(u) > 16<<10 {
		return nil, st.api.invalid("integrationConfig must be at most 16 KiB")
	}
	if _, exists := cfg.integrations[key]; !exists && len(cfg.integrations) >= ccmpMaxIntegrations {
		return nil, ccmpNewErr(http.StatusPaymentRequired, "ServiceQuotaExceededException", "at most %d integrations per instance", ccmpMaxIntegrations)
	}
	next := make(map[string]map[string]any, len(cfg.integrations)+1)
	for k, v := range cfg.integrations {
		next[k] = v
	}
	next[key] = ccmpCopyMap(u)
	cfg.integrations = next
	return map[string]any{}, nil
}

func (st *ccmpStore) ccmp2DeleteIntegration(in map[string]any) (map[string]any, *ccmpErr) {
	key, ok := ccmp2IntegrationKey(ccmpMap(in, "integrationIdentifier"))
	if !ok {
		return nil, st.api.invalid("integrationIdentifier must set exactly one integration")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.onboardedLocked(ccmpStr(in, "connectInstanceId"))
	if err != nil {
		return nil, err
	}
	if _, exists := cfg.integrations[key]; !exists {
		return nil, st.notFound("integration not found")
	}
	next := make(map[string]map[string]any, len(cfg.integrations))
	for k, v := range cfg.integrations {
		if k != key {
			next[k] = v
		}
	}
	cfg.integrations = next
	return map[string]any{}, nil
}

func (st *ccmpStore) ccmp2ListIntegrations(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.onboardedLocked(ccmpStr(in, "connectInstanceId"))
	if err != nil {
		return nil, err
	}
	keys := ccmpSortedKeys(cfg.integrations)
	start, end, next, perr := ccmpPage(st.api, ccmpStr(in, "nextToken"), ccmpInt(in, "maxResults", 50), len(keys))
	if perr != nil {
		return nil, perr
	}
	items := make([]any, 0, end-start)
	for _, k := range keys[start:end] {
		items = append(items, ccmpCopyMap(cfg.integrations[k]))
	}
	out := map[string]any{"integrationSummaryList": items}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func (st *ccmpStore) ccmp2PutInstanceLimits(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.onboardedLocked(ccmpStr(in, "connectInstanceId"))
	if err != nil {
		return nil, err
	}
	cfg.commLimits = ccmpCopyMap(ccmpMap(in, "communicationLimitsConfig"))
	return map[string]any{}, nil
}

func (st *ccmpStore) ccmp2GetInstanceLimits(in map[string]any) (map[string]any, *ccmpErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.onboardedLocked(ccmpStr(in, "connectInstanceId"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"communicationLimitsConfig": ccmpCopyMap(cfg.commLimits)}, nil
}
