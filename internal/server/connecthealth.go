package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Connect Health: REST JSON signed "health-agent". AWS Health (the
// JSON 1.1 "health" service) is a different service: this router claims only
// requests signed health-agent (or unsigned to a health-agent.* host), so
// Health keeps its traffic. Requests are decoded by ccmpDecode
// (connectcampaigns_rest.go) except the medical scribe event stream; state
// lives in connecthealth_store.go.

const (
	chlthMaxStreamEvents = 2000
	chlthScribeOp        = "StartMedicalScribeListeningSession"
)

var chlthAPI = &ccmpAPI{
	signing: "health-agent", badRequest: "ValidationException",
	model: awsmodels.ConnectHealthModel, ops: connectHealthOperations,
}

type chlthHandler func(st *chlthStore, in map[string]any) (map[string]any, *ccmpErr)

var chlthHandlers = map[string]chlthHandler{
	"ActivateSubscription":             (*chlthStore).activateSubscription,
	"CreateDataset":                    (*chlthStore).createDataset,
	"CreateDomain":                     (*chlthStore).createDomain,
	"CreateSubscription":               (*chlthStore).createSubscription,
	"DeactivateSubscription":           (*chlthStore).deactivateSubscription,
	"DeleteDataset":                    (*chlthStore).deleteDataset,
	"DeleteDomain":                     (*chlthStore).deleteDomain,
	"GetDataset":                       (*chlthStore).getDataset,
	"GetDomain":                        (*chlthStore).getDomain,
	"GetMedicalCodingJob":              (*chlthStore).getMedicalCodingJob,
	"GetMedicalScribeListeningSession": (*chlthStore).getScribeSession,
	"GetPatientInsightsJob":            (*chlthStore).getPatientInsightsJob,
	"GetSubscription":                  (*chlthStore).getSubscription,
	"ListDatasets":                     (*chlthStore).listDatasets,
	"ListDomains":                      (*chlthStore).listDomains,
	"ListSubscriptions":                (*chlthStore).listSubscriptions,
	"ListTagsForResource":              (*chlthStore).listTags,
	"StartMedicalCodingJob":            (*chlthStore).startMedicalCodingJob,
	"StartPatientInsightsJob":          (*chlthStore).startPatientInsightsJob,
	"SubmitFeedback":                   (*chlthStore).submitFeedback,
	"TagResource":                      (*chlthStore).tagResource,
	"UntagResource":                    (*chlthStore).untagResource,
}

func (s *Server) handleConnectHealthRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "health-agent" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "health-agent.")) {
		return false
	}
	if op, _, ok := ccmpRoute(chlthAPI.ops, r.Method, rawRequestPath(r)); ok && op.Name == chlthScribeOp {
		if cerr := s.chlthScribe(w, r); cerr != nil {
			respondChlthError(w, cerr)
		}
		return true
	}
	op, in, cerr := s.ccmpDecode(r, chlthAPI)
	var out map[string]any
	if cerr == nil {
		out, cerr = chlthHandlers[op.Name](s.connectHealth, in)
	}
	if cerr != nil {
		respondChlthError(w, cerr)
		return true
	}
	status := http.StatusOK
	if op.Status != 0 {
		status = op.Status
	}
	model := chlthAPI.model()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status != http.StatusNoContent {
		body, _ := json.Marshal(model.Conform(model.Operations[op.Name].Output, out))
		_, _ = w.Write(body)
	}
	return true
}

func respondChlthError(w http.ResponseWriter, e *ccmpErr) {
	body, _ := json.Marshal(map[string]string{"message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func chlthInvalid(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusBadRequest, "ValidationException", format, args...)
}

func chlthNotFound(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func chlthConflict(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusConflict, "ConflictException", format, args...)
}

func chlthQuota(format string, args ...any) *ccmpErr {
	return ccmpNewErr(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

// chlthScribeHeaders are the session settings carried as headers.
var chlthScribeHeaders = []struct{ header, member string }{
	{"x-amzn-medscribe-session-id", "sessionId"},
	{"x-amzn-medscribe-domain-id", "domainId"},
	{"x-amzn-medscribe-subscription-id", "subscriptionId"},
	{"x-amzn-medscribe-language-code", "languageCode"},
	{"x-amzn-medscribe-sample-rate", "mediaSampleRateHertz"},
	{"x-amzn-medscribe-media-encoding", "mediaEncoding"},
}

// chlthScribe answers StartMedicalScribeListeningSession. The request stream
// (configuration, audio and session-control events) must declare its length
// and is read whole; each audio chunk is answered with a transcript segment
// placed by its duration at the session's sample rate.
// ponytail: no speech recognition, so segments carry timing but no words.
func (s *Server) chlthScribe(w http.ResponseWriter, r *http.Request) *ccmpErr {
	if r.ContentLength < 0 || r.ContentLength > ccmpMaxBody {
		return chlthInvalid("the event stream must declare a Content-Length of at most 1 MiB")
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "health-agent"); !ok {
		return ccmpNewErr(status, code, "%s", msg)
	}
	model := chlthAPI.model()
	input := model.Shapes[model.Operations[chlthScribeOp].Input]
	settings := map[string]any{}
	for _, h := range chlthScribeHeaders {
		raw := strings.TrimSpace(r.Header.Get(h.header))
		if raw == "" {
			return chlthInvalid("header %s is required", h.header)
		}
		var v any = raw
		if h.member == "mediaSampleRateHertz" {
			n, err := strconv.ParseInt(raw, 10, 32)
			if err != nil {
				return chlthInvalid("%s must be an integer", h.header)
			}
			v = float64(n)
		}
		if problems := model.Validate(input.Members[h.member].Shape, v); len(problems) > 0 {
			return chlthInvalid("%s: %s", h.header, strings.Join(problems, "; "))
		}
		settings[h.member] = v
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, ccmpMaxBody))
	if err != nil {
		return chlthInvalid("unable to read the request stream")
	}
	events, err := brtReadEvents(body)
	if err != nil {
		return chlthInvalid("the request body is not a valid event stream")
	}
	if len(events) > chlthMaxStreamEvents {
		return chlthInvalid("a stream can carry at most %d events", chlthMaxStreamEvents)
	}
	var config map[string]any
	var chunks []int
	ended := false
	for _, ev := range events {
		switch t := brtHeaderString(ev, ":event-type"); t {
		case "configurationEvent":
			cfg := map[string]any{}
			if json.Unmarshal(ev.Payload, &cfg) != nil {
				return chlthInvalid("configurationEvent payload is not a JSON object")
			}
			if problems := model.Validate("MedicalScribeConfigurationEvent", cfg); len(problems) > 0 {
				return chlthInvalid("%s", strings.Join(problems, "; "))
			}
			config, _ = model.Conform("MedicalScribeConfigurationEvent", cfg).(map[string]any)
		case "binaryAudioEvent":
			chunks = append(chunks, len(ev.Payload))
		case "audioEvent":
			audio := map[string]any{}
			if json.Unmarshal(ev.Payload, &audio) != nil || ccmpStr(audio, "audioChunk") == "" {
				return chlthInvalid("audioEvent needs an audioChunk")
			}
			pcm, err := base64.StdEncoding.DecodeString(ccmpStr(audio, "audioChunk"))
			if err != nil {
				return chlthInvalid("audioChunk is not base64")
			}
			chunks = append(chunks, len(pcm))
		case "sessionControlEvent":
			ended = true
		default:
			return chlthInvalid("unexpected inbound event %q", t)
		}
	}
	if config == nil {
		return chlthInvalid("the stream must start with a configurationEvent")
	}
	cerr := s.connectHealth.startScribeSession(settings, config, ended)
	if cerr != nil {
		return cerr
	}
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	// Echo the validated settings, not the raw request headers.
	for _, h := range chlthScribeHeaders {
		w.Header().Set(h.header, fmt.Sprint(settings[h.member]))
	}
	w.WriteHeader(http.StatusOK)
	enc := eventstream.NewEncoder()
	rate, _ := settings["mediaSampleRateHertz"].(float64)
	offset := 0.0
	for i, n := range chunks {
		// 16-bit PCM; FLAC is compressed, so its offsets are an estimate.
		secs := float64(n) / (2 * rate)
		seg, _ := json.Marshal(map[string]any{"transcriptSegment": map[string]any{
			"segmentId": strconv.Itoa(i + 1), "audioBeginOffset": offset, "audioEndOffset": offset + secs,
			"isPartial": false, "channelId": "0",
		}})
		offset += secs
		msg := eventstream.Message{Payload: seg}
		msg.Headers.Set(":message-type", eventstream.StringValue("event"))
		msg.Headers.Set(":event-type", eventstream.StringValue("transcriptEvent"))
		msg.Headers.Set(":content-type", eventstream.StringValue("application/json"))
		_ = enc.Encode(w, msg)
	}
	return nil
}
