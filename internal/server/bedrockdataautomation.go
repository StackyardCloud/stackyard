package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Bedrock Data Automation: REST JSON, signed "bedrock" like Bedrock,
// Bedrock Runtime, Agents and AgentCore. The router claims a request only
// when it is signed for bedrock (or unsigned to a bedrock-data-automation.*
// host), carries no X-Amz-Target and its method and path are one of this
// model's operations; the shared /listTagsForResource, /tagResource and
// /untagResource paths are claimed only for ARNs of this service's resource
// types. Projects and blueprints live in bedrockdataautomation_store.go,
// libraries in bedrockdataautomation_library.go and blueprint optimization in
// bedrockdataautomation_optimize.go. The REST decoding here is shared with
// the SageMaker Job and Training Session runtimes.

const (
	bdaSigningName = "bedrock"
	bdaHost        = "bedrock-data-automation."
	// ponytail: 1 MiB covers any control-plane request; schemas (100,000
	// characters) are the largest members.
	bdaMaxBody = 1 << 20
)

type bdaErr struct {
	status    int
	code, msg string
}

func bdaError(status int, code, format string, args ...any) *bdaErr {
	return &bdaErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

func bdaInvalid(format string, args ...any) *bdaErr {
	return bdaError(http.StatusBadRequest, "ValidationException", format, args...)
}

func bdaNotFound(format string, args ...any) *bdaErr {
	return bdaError(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func bdaConflict(format string, args ...any) *bdaErr {
	return bdaError(http.StatusConflict, "ConflictException", format, args...)
}

func bdaQuota(format string, args ...any) *bdaErr {
	return bdaError(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

// bdaRESTOp is one REST operation of a catalog: method, URI template and the
// status code of its success response.
type bdaRESTOp struct {
	Name   string
	Method string
	URI    string
	Code   int
}

func bdaRoute(ops []bdaRESTOp, method, path string) (bdaRESTOp, map[string]string, bool) {
	for _, op := range ops {
		if op.Method != method {
			continue
		}
		if params, ok := connectPathParams(op.URI, path); ok {
			return op, params, true
		}
	}
	return bdaRESTOp{}, nil, false
}

// bdaRESTRequest is a decoded REST call: the model-checked input (body, URI,
// query and header members) and, for operations whose body is a blob
// payload, the raw body.
type bdaRESTRequest struct {
	op  bdaRESTOp
	in  map[string]any
	raw []byte
}

// bdaDecodeREST checks the declared length and the signature, decodes the
// JSON body (or keeps it raw when payload names the blob member that is the
// body), validates and conforms it, then binds URI, query and header
// members, each converted to its shape and validated.
func (s *Server) bdaDecodeREST(r *http.Request, model *awsmodels.Model, op bdaRESTOp, params map[string]string, maxBody int64, signing, payload string) (*bdaRESTRequest, *bdaErr) {
	// A declared length bounds what is read; refuse chunked bodies.
	if r.ContentLength < 0 || r.ContentLength > maxBody {
		return nil, bdaInvalid("request body must declare a Content-Length of at most %d bytes", maxBody)
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, signing); !ok {
		return nil, bdaError(status, code, "%s", msg)
	}
	raw, err := readBodyBytes(r)
	if err != nil || int64(len(raw)) > maxBody {
		return nil, bdaInvalid("unable to read request body")
	}
	shapeName := model.Operations[op.Name].Input
	in := map[string]any{}
	if payload == "" {
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil || in == nil {
				return nil, bdaInvalid("request body is not a JSON object")
			}
		}
		if problems := model.Validate(shapeName, in); len(problems) > 0 {
			return nil, bdaInvalid("%d validation error(s) detected: %s", len(problems), strings.Join(problems, "; "))
		}
		in, _ = model.Conform(shapeName, in).(map[string]any)
		if in == nil {
			in = map[string]any{}
		}
	}
	shape := model.Shapes[shapeName]
	if shape == nil {
		return &bdaRESTRequest{op: op, in: in, raw: raw}, nil
	}
	q := r.URL.Query()
	// Located members are bound after Conform so a body can't set them.
	for member, ref := range shape.Members {
		var value any
		switch ref.Location {
		case "uri":
			v, ok := params[ref.LocationName]
			if !ok {
				continue
			}
			value = v
		case "querystring":
			vals, ok := q[ref.LocationName]
			if !ok {
				continue
			}
			if len(vals) > 200 {
				return nil, bdaInvalid("%s takes at most 200 values", member)
			}
			value = vals
		case "header":
			v := strings.TrimSpace(r.Header.Get(ref.LocationName))
			if v == "" {
				continue
			}
			value = v
		default:
			continue
		}
		conv, err := nmConvert(model, ref.Shape, value)
		if err != nil {
			return nil, bdaInvalid("%s %s", member, err.Error())
		}
		if problems := model.Validate(ref.Shape, conv); len(problems) > 0 {
			_, reason, _ := strings.Cut(problems[0], ": ")
			return nil, bdaInvalid("%s %s", member, reason)
		}
		in[member] = conv
	}
	for _, req := range shape.Required {
		if req == payload {
			if len(raw) == 0 {
				return nil, bdaInvalid("missing required member %s", req)
			}
			continue
		}
		if _, ok := in[req]; !ok {
			return nil, bdaInvalid("missing required member %s", req)
		}
	}
	return &bdaRESTRequest{op: op, in: in, raw: raw}, nil
}

func respondBDAError(w http.ResponseWriter, e *bdaErr) {
	body, _ := json.Marshal(map[string]string{"message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// respondBDAJSON writes a marshalled JSON success body.
func respondBDAJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// bdaTagPaths are the tagging paths Bedrock Data Automation shares with the
// Bedrock control plane.
var bdaTagPaths = map[string]bool{"/listTagsForResource": true, "/tagResource": true, "/untagResource": true}

// bdaClaims reports whether r is a Bedrock Data Automation request.
func bdaClaims(r *http.Request) (bdaRESTOp, map[string]string, bool) {
	if strings.TrimSpace(r.Header.Get("X-Amz-Target")) != "" {
		return bdaRESTOp{}, nil, false
	}
	hint := strings.TrimSpace(sigV4ServiceHint(r))
	if hint != bdaSigningName && !(hint == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Host)), bdaHost)) {
		return bdaRESTOp{}, nil, false
	}
	path := rawRequestPath(r)
	op, params, ok := bdaRoute(bdaOperations, r.Method, path)
	if !ok {
		return bdaRESTOp{}, nil, false
	}
	if bdaTagPaths[path] && !bdaTagTargetIsOurs(r) {
		return bdaRESTOp{}, nil, false
	}
	return op, params, true
}

// bdaTagTargetIsOurs peeks at a tagging request's resourceARN. Only a
// declared, bounded body is read (readBodyBytes restores it for whichever
// router takes the request).
func bdaTagTargetIsOurs(r *http.Request) bool {
	if r.ContentLength <= 0 || r.ContentLength > bdaMaxBody {
		return false
	}
	raw, err := readBodyBytes(r)
	if err != nil {
		return false
	}
	var body struct {
		ResourceARN string `json:"resourceARN"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	_, ok := bdaKindOf(body.ResourceARN)
	return ok
}

func (s *Server) handleBedrockDataAutomationRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	op, params, ok := bdaClaims(r)
	if !ok {
		return false
	}
	model := awsmodels.BedrockDataAutomationModel()
	req, derr := s.bdaDecodeREST(r, model, op, params, bdaMaxBody, bdaSigningName, "")
	if derr != nil {
		respondBDAError(w, derr)
		return true
	}
	body, derr := s.bdaRun(op.Name, s.withS3Caller(req.in, r))
	if derr != nil {
		respondBDAError(w, derr)
		return true
	}
	respondBDAJSON(w, op.Code, body)
	return true
}
