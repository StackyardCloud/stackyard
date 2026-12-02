package server

import (
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Connect Outbound Campaigns (v1): REST JSON signed "connect-campaigns".
// V2 signs the same name, so this router claims only paths outside /v2/ and
// the v2 router (connectcampaignsv2.go) claims the rest. State lives in
// connectcampaigns_store.go.

var ccmpV1API = &ccmpAPI{
	signing: "connect-campaigns", badRequest: "ValidationException",
	model: awsmodels.ConnectCampaignsModel, ops: connectCampaignsOperations,
}

type ccmpHandler func(st *ccmpStore, in map[string]any) (map[string]any, *ccmpErr)

var ccmpV1Handlers = map[string]ccmpHandler{
	"CreateCampaign":                   (*ccmpStore).createCampaignV1,
	"DeleteCampaign":                   (*ccmpStore).deleteCampaign,
	"DeleteConnectInstanceConfig":      (*ccmpStore).deleteConnectInstanceConfig,
	"DeleteInstanceOnboardingJob":      (*ccmpStore).deleteInstanceOnboardingJob,
	"DescribeCampaign":                 (*ccmpStore).describeCampaign,
	"GetCampaignState":                 (*ccmpStore).getCampaignState,
	"GetCampaignStateBatch":            (*ccmpStore).getCampaignStateBatch,
	"GetConnectInstanceConfig":         (*ccmpStore).getConnectInstanceConfig,
	"GetInstanceOnboardingJobStatus":   (*ccmpStore).getInstanceOnboardingJobStatus,
	"ListCampaigns":                    (*ccmpStore).listCampaigns,
	"ListTagsForResource":              (*ccmpStore).listTags,
	"PauseCampaign":                    (*ccmpStore).pauseCampaign,
	"PutDialRequestBatch":              (*ccmpStore).putDialRequestBatch,
	"ResumeCampaign":                   (*ccmpStore).resumeCampaign,
	"StartCampaign":                    (*ccmpStore).startCampaign,
	"StartInstanceOnboardingJob":       (*ccmpStore).startInstanceOnboardingJob,
	"StopCampaign":                     (*ccmpStore).stopCampaign,
	"TagResource":                      (*ccmpStore).tagResource,
	"UntagResource":                    (*ccmpStore).untagResource,
	"UpdateCampaignDialerConfig":       (*ccmpStore).updateCampaignDialerConfig,
	"UpdateCampaignName":               (*ccmpStore).updateCampaignName,
	"UpdateCampaignOutboundCallConfig": (*ccmpStore).updateCampaignOutboundCallConfig,
}

// ccmpClaims reports whether r is Outbound Campaigns traffic: signed for
// connect-campaigns, or unsigned to a connect-campaigns.* host.
func ccmpClaims(r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	return hint == "connect-campaigns" || (hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "connect-campaigns."))
}

func (s *Server) handleConnectCampaignsRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !ccmpClaims(r) || strings.HasPrefix(rawRequestPath(r), "/v2/") {
		return false
	}
	s.ccmpServe(w, r, ccmpV1API, ccmpV1Handlers, s.connectCampaigns)
	return true
}

// ---- v1 handlers ----

// ccmpV1DialerCheck checks the dialer union and that dialers that put calls
// through to agents have a queue.
func (st *ccmpStore) ccmpV1DialerCheck(dialer, call map[string]any) *ccmpErr {
	kind, _, ok := ccmpUnion(dialer)
	if !ok {
		return st.api.invalid("dialerConfig must set exactly one dialer")
	}
	if kind != "agentlessDialerConfig" && call != nil && ccmpStr(call, "connectQueueId") == "" {
		return st.api.invalid("%s needs outboundCallConfig.connectQueueId", kind)
	}
	return nil
}

func (st *ccmpStore) createCampaignV1(in map[string]any) (map[string]any, *ccmpErr) {
	call := ccmpMap(in, "outboundCallConfig")
	if err := st.ccmpV1DialerCheck(ccmpMap(in, "dialerConfig"), call); err != nil {
		return nil, err
	}
	doc := map[string]any{"dialerConfig": ccmpCopy(in["dialerConfig"]), "outboundCallConfig": ccmpCopy(call)}
	return st.createCampaign(in, doc, ccmpStr(call, "connectContactFlowId"), ccmpStr(call, "connectQueueId"))
}

func (st *ccmpStore) updateCampaignDialerConfig(in map[string]any) (map[string]any, *ccmpErr) {
	dialer := ccmpMap(in, "dialerConfig")
	st.mu.Lock()
	c, err := st.campaignLocked(ccmpStr(in, "id"))
	var call map[string]any
	if err == nil {
		call = ccmpCopyMap(ccmpMap(c.doc, "outboundCallConfig"))
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := st.ccmpV1DialerCheck(dialer, call); err != nil {
		return nil, err
	}
	return st.updateDoc(ccmpStr(in, "id"), "dialerConfig", dialer)
}

// updateCampaignOutboundCallConfig merges the given members into the call
// settings; a new contact flow must exist in the campaign's instance.
func (st *ccmpStore) updateCampaignOutboundCallConfig(in map[string]any) (map[string]any, *ccmpErr) {
	id := ccmpStr(in, "id")
	st.mu.Lock()
	c, err := st.campaignLocked(id)
	instance := ""
	if err == nil {
		instance = c.instance
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if flow := ccmpStr(in, "connectContactFlowId"); flow != "" {
		if err := st.connectRefs(instance, flow, ""); err != nil {
			return nil, err
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	c, err = st.campaignLocked(id)
	if err != nil {
		return nil, err
	}
	call := ccmpCopyMap(ccmpMap(c.doc, "outboundCallConfig"))
	for _, k := range []string{"connectContactFlowId", "connectSourcePhoneNumber", "answerMachineDetectionConfig"} {
		if v, ok := in[k]; ok {
			call[k] = ccmpCopy(v)
		}
	}
	doc := ccmpCopyMap(c.doc)
	doc["outboundCallConfig"] = call
	if err := st.setDocLocked(c, doc); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (st *ccmpStore) putDialRequestBatch(in map[string]any) (map[string]any, *ccmpErr) {
	return st.putRequests(ccmpStr(in, "id"), ccmpList(in, "dialRequests"), nil)
}
