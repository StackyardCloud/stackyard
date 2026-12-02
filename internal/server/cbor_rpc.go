package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Shared server for AWS services modelled with both smithy.protocols#rpcv2Cbor
// and aws.protocols#awsJson1_0. Both wire formats reach the same handlers:
//
//   - RPC v2 CBOR: POST /service/<ServiceName>/operation/<Op>, header
//     Smithy-Protocol: rpc-v2-cbor, Content-Type: application/cbor (no body
//     for empty input). Replies carry Smithy-Protocol and a CBOR body; errors
//     add __type with the error's absolute shape ID.
//   - awsJson1_0: POST / with X-Amz-Target <ServiceName>.<Op>. The AWS CLI
//     (botocore prefers json over smithy-rpc-v2-cbor) speaks this one.
//
// CBOR input is decoded by cbor.go and rewritten into encoding/json's shapes,
// so the model check, conform and handlers are protocol-blind; output is
// conformed to the model and, for CBOR, typed by the output shape (integers,
// tag-1 timestamps, byte-string blobs).

const (
	cborProtocol    = "rpc-v2-cbor"
	cborContentType = "application/cbor"
	cborJSONType    = "application/x-amz-json-1.0"
	// ponytail: 64 KiB covers every request these services model (the largest
	// is a 16,000-character UserData) and bounds what one call stores.
	cborMaxBody = 64 << 10
)

type cborErr struct {
	status    int
	code, msg string
	fields    map[string]any // extra error members (ResourceId, Reason, ...)
}

func cborErrorf(status int, code, format string, args ...any) *cborErr {
	return &cborErr{status: status, code: code, msg: fmt.Sprintf(format, args...)}
}

// with returns a copy of e carrying one more error member.
func (e *cborErr) with(key string, value any) *cborErr {
	fields := make(map[string]any, len(e.fields)+1)
	for k, v := range e.fields {
		fields[k] = v
	}
	fields[key] = value
	return &cborErr{status: e.status, code: e.code, msg: e.msg, fields: fields}
}

// cborRequest is one decoded call: the model-conformed input.
type cborRequest struct {
	in map[string]any
}

type cborHandler func(s *Server, req cborRequest) (map[string]any, *cborErr)

// cborAPI describes one service served by cborServe.
type cborAPI struct {
	service    string // Smithy service shape name (botocore targetPrefix)
	namespace  string // Smithy namespace, for absolute error shape IDs
	signing    string // SigV4 signing name
	host       string // host prefix for unsigned requests
	messageKey string // "message" or "Message", as the error shapes spell it
	// invalid builds the error for input that fails the model check.
	invalid  func(msg string) *cborErr
	model    func() *awsmodels.Model
	handlers map[string]cborHandler
}

// cborClaims reports whether r is api's traffic and which protocol it uses.
// Only requests signed for api.signing, or unsigned to api's host, are taken.
func cborClaims(r *http.Request, api *cborAPI) (op string, isCBOR, ok bool) {
	if r.Method != http.MethodPost {
		return "", false, false
	}
	if rest, found := strings.CutPrefix(r.URL.Path, "/service/"); found {
		svc, operation, found := strings.Cut(rest, "/operation/")
		// Servers should also accept the absolute service shape ID.
		if !found || (svc != api.service && svc != api.namespace+"#"+api.service) {
			return "", false, false
		}
		op, isCBOR = operation, true
	} else if target, found := strings.CutPrefix(strings.TrimSpace(r.Header.Get("X-Amz-Target")), api.service+"."); found && r.URL.Path == "/" {
		op = target
	} else {
		return "", false, false
	}
	switch sigV4ServiceHint(r) {
	case api.signing:
		return op, isCBOR, true
	case "":
		return op, isCBOR, strings.HasPrefix(strings.ToLower(r.Host), api.host)
	}
	return "", false, false
}

// cborServe checks framing, body length and signature, decodes the body for
// either protocol, validates and conforms it against the CLI model, runs the
// handler and writes its output conformed to the output shape.
func (s *Server) cborServe(w http.ResponseWriter, r *http.Request, api *cborAPI) bool {
	op, isCBOR, ok := cborClaims(r, api)
	if !ok {
		return false
	}
	fail := func(e *cborErr) bool {
		if isCBOR {
			cborRespondError(w, api, e)
		} else {
			cborRespondJSONError(w, api, e)
		}
		return true
	}
	if isCBOR {
		if r.Header.Get("Smithy-Protocol") != cborProtocol {
			return fail(api.invalid("the Smithy-Protocol header must be " + cborProtocol))
		}
		// The protocol requires X-Amz-Target requests to be refused here.
		if r.Header.Get("X-Amz-Target") != "" || r.Header.Get("X-Amzn-Target") != "" {
			return fail(api.invalid("rpc-v2-cbor requests must not carry X-Amz-Target"))
		}
	}
	// A declared length bounds what is read; chunked bodies are refused.
	if r.ContentLength < 0 || r.ContentLength > cborMaxBody {
		return fail(api.invalid(fmt.Sprintf("request body must declare a Content-Length of at most %d bytes", cborMaxBody)))
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, api.signing); !ok {
		return fail(&cborErr{status: status, code: code, msg: msg})
	}
	h := api.handlers[op]
	if h == nil {
		return fail(cborErrorf(http.StatusBadRequest, "UnknownOperationException", "the operation in the request path is not part of this service"))
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, cborMaxBody))
	if err != nil {
		return fail(cborErrorf(http.StatusBadRequest, "SerializationException", "the request body couldn't be read"))
	}
	in, derr := cborDecodeInput(raw, isCBOR, r.Header.Get("Content-Type"))
	if derr != nil {
		return fail(derr)
	}
	model := api.model()
	shapes := model.Operations[op]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		return fail(api.invalid(strings.Join(problems, "; ")))
	}
	// Conform drops members the input shape doesn't define, so callers can't
	// reach the store's own fields.
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	out, herr := h(s, cborRequest{in: conformed})
	if herr != nil {
		return fail(herr)
	}
	// Handlers build their output under their store lock; nothing in it is
	// shared with stored records.
	for _, k := range []string{"nextToken", "NextToken"} {
		if out[k] == "" {
			delete(out, k)
		}
	}
	result := model.Conform(shapes.Output, out)
	if !isCBOR {
		body, _ := json.Marshal(result)
		w.Header().Set("Content-Type", cborJSONType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return true
	}
	body, err := cborAppend(nil, cborShape(model, shapes.Output, result))
	if err != nil {
		return fail(cborErrorf(http.StatusInternalServerError, "InternalServerException", "the response couldn't be encoded"))
	}
	w.Header().Set("Smithy-Protocol", cborProtocol)
	w.Header().Set("Content-Type", cborContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

// cborDecodeInput decodes a request body into encoding/json's value shapes.
func cborDecodeInput(raw []byte, isCBOR bool, contentType string) (map[string]any, *cborErr) {
	in := map[string]any{}
	if len(raw) == 0 {
		return in, nil
	}
	if !isCBOR {
		if strings.TrimSpace(string(raw)) == "" {
			return in, nil
		}
		if err := json.Unmarshal(raw, &in); err != nil || in == nil {
			return nil, cborErrorf(http.StatusBadRequest, "SerializationException", "the request body is not a JSON object")
		}
		return in, nil
	}
	if mt, _, _ := strings.Cut(contentType, ";"); !strings.EqualFold(strings.TrimSpace(mt), cborContentType) {
		return nil, cborErrorf(http.StatusUnsupportedMediaType, "UnsupportedMediaTypeException", "the request body must be %s", cborContentType)
	}
	v, err := cborDecode(raw)
	if err != nil {
		return nil, cborErrorf(http.StatusBadRequest, "SerializationException", "invalid CBOR body: %v", err)
	}
	obj, ok := cborJSONValue(v).(map[string]any)
	if !ok {
		return nil, cborErrorf(http.StatusBadRequest, "SerializationException", "the request body must be a CBOR map")
	}
	// A null member is an absent member.
	for k, item := range obj {
		if item == nil {
			delete(obj, k)
		}
	}
	return obj, nil
}

// cborErrorBody builds an error's members. Messages and string members can
// carry caller input (member names, IDs), so they are HTML-escaped: CBOR
// bodies aren't HTML, but a browser sniffing one must never see markup.
func cborErrorBody(api *cborAPI, e *cborErr) map[string]any {
	body := make(map[string]any, len(e.fields)+2)
	for k, v := range e.fields {
		if s, ok := v.(string); ok {
			v = html.EscapeString(s)
		}
		body[k] = v
	}
	body[api.messageKey] = html.EscapeString(e.msg)
	return body
}

func cborRespondError(w http.ResponseWriter, api *cborAPI, e *cborErr) {
	body := cborErrorBody(api, e)
	body["__type"] = api.namespace + "#" + e.code
	raw, err := cborAppend(nil, body)
	if err != nil {
		raw, _ = cborAppend(nil, map[string]any{"__type": api.namespace + "#InternalServerException", api.messageKey: "error"})
	}
	w.Header().Set("Smithy-Protocol", cborProtocol)
	w.Header().Set("Content-Type", cborContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(raw)
}

func cborRespondJSONError(w http.ResponseWriter, api *cborAPI, e *cborErr) {
	body := cborErrorBody(api, e)
	body["__type"] = api.namespace + "#" + e.code
	raw, _ := json.Marshal(body)
	w.Header().Set("Content-Type", cborJSONType)
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(raw)
}

// cborShape types a conformed (encoding/json-shaped) value by its model shape
// for CBOR: integers as integers, timestamps as time.Time (tag 1), blobs as
// byte strings.
func cborShape(model *awsmodels.Model, shapeName string, v any) any {
	s := model.Shapes[shapeName]
	if s == nil || v == nil {
		return v
	}
	switch s.Type {
	case "structure":
		obj, ok := v.(map[string]any)
		if !ok {
			return v
		}
		out := make(map[string]any, len(obj))
		for k, item := range obj {
			if ref, ok := s.Members[k]; ok && item != nil {
				out[k] = cborShape(model, ref.Shape, item)
			}
		}
		return out
	case "list":
		items, ok := v.([]any)
		if !ok || s.Member == nil {
			return v
		}
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = cborShape(model, s.Member.Shape, item)
		}
		return out
	case "map":
		obj, ok := v.(map[string]any)
		if !ok || s.Value == nil {
			return v
		}
		out := make(map[string]any, len(obj))
		for k, item := range obj {
			out[k] = cborShape(model, s.Value.Shape, item)
		}
		return out
	case "integer", "long", "short", "byte":
		if n, ok := v.(float64); ok && n == math.Trunc(n) && math.Abs(n) < 1<<63 {
			return int64(n)
		}
	case "timestamp":
		switch t := v.(type) {
		case float64:
			return time.UnixMilli(int64(math.Round(t * 1000))).UTC()
		case string:
			if ts, err := time.Parse(time.RFC3339Nano, t); err == nil {
				return ts.UTC()
			}
		}
	case "blob":
		if str, ok := v.(string); ok {
			if b, err := base64.StdEncoding.DecodeString(str); err == nil {
				return b
			}
			return []byte(str)
		}
	}
	return v
}

// ---- request helpers shared by the rpc-v2-cbor services ----

func cborStr(in map[string]any, key string) string {
	v, _ := in[key].(string)
	return v
}

func cborObj(in map[string]any, key string) map[string]any {
	v, _ := in[key].(map[string]any)
	return v
}

func cborList(in map[string]any, key string) []any {
	v, _ := in[key].([]any)
	return v
}

func cborStrings(in map[string]any, key string) []string {
	var out []string
	for _, v := range cborList(in, key) {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func cborBool(in map[string]any, key string) (bool, bool) {
	v, ok := in[key].(bool)
	return v, ok
}

// cborNum reads an optional integer member; the model has checked its range.
func cborNum(in map[string]any, key string, def int) int {
	if v, ok := in[key].(float64); ok && v >= math.MinInt32 && v <= math.MaxInt32 {
		return int(v)
	}
	return def
}

func cborEpoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// cborPage slices n items by an offset token and a page size.
func cborPage(token string, n, limit int, bad func(string) *cborErr) (int, int, string, *cborErr) {
	start := 0
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", bad("the pagination token is not valid")
		}
		start = int(v)
	}
	end := min(start+max(limit, 1), n)
	next := ""
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, nil
}

// cborUnion returns the single member set in a union value, or an error.
func cborUnion(in map[string]any, key string, bad func(string) *cborErr) (string, string, *cborErr) {
	u := cborObj(in, key)
	if len(u) != 1 {
		return "", "", bad(key + " must set exactly one member")
	}
	for k, v := range u {
		s, _ := v.(string)
		if s == "" {
			return "", "", bad(key + "." + k + " must be a non-empty string")
		}
		return k, s, nil
	}
	return "", "", nil
}

// cborTokens remembers idempotency tokens (clientToken) for one store; the
// caller holds that store's lock.
type cborTokens struct {
	m     map[string]cborToken
	order []string
}

type cborToken struct{ fingerprint, id string }

// ponytail: FIFO of 1,024 tokens per store; real retries arrive within
// seconds, so older tokens are simply forgotten.
const cborMaxTokens = 1024

func cborFingerprint(op string, in map[string]any) string {
	trimmed := make(map[string]any, len(in))
	for k, v := range in {
		if k != "clientToken" && k != "ClientToken" {
			trimmed[k] = v
		}
	}
	raw, _ := json.Marshal(trimmed)
	return op + ":" + string(raw)
}

// lookup returns the resource ID a token produced, and whether the token was
// reused for a different request.
func (t *cborTokens) lookup(op, token string, in map[string]any) (id string, hit, mismatch bool) {
	if token == "" || t.m == nil {
		return "", false, false
	}
	prev, ok := t.m[token]
	if !ok {
		return "", false, false
	}
	if prev.fingerprint != cborFingerprint(op, in) {
		return "", false, true
	}
	return prev.id, true, false
}

func (t *cborTokens) remember(op, token string, in map[string]any, id string) {
	if token == "" {
		return
	}
	if t.m == nil {
		t.m = map[string]cborToken{}
	}
	if _, ok := t.m[token]; !ok {
		t.order = append(t.order, token)
	}
	t.m[token] = cborToken{fingerprint: cborFingerprint(op, in), id: id}
	for len(t.order) > cborMaxTokens {
		delete(t.m, t.order[0])
		t.order = t.order[1:]
	}
}

// cborRandomID returns n lowercase alphanumerics from crypto/rand.
func cborRandomID(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// cborOperation is one catalog entry in a service's *_ops.go.
type cborOperation struct{ Name string }

func cborAnyStrings(items []string) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}
