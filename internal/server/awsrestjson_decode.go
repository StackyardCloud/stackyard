package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Small REST JSON helpers shared by Agent Registry, UXC, Sustainability,
// SimpleDB v2 and WorkMail Message Flow. Each service keeps its own router,
// error shapes and response writer; these only decode and page.

// rjdErr is a decode failure: the service maps it onto its own error shape.
type rjdErr struct {
	status    int
	code, msg string
}

// rjdOp is one REST operation from a service catalog.
type rjdOp struct{ Name, Method, URI string }

// rjdRoute matches method and raw path against ops. A trailing {name+} label
// is greedy (it takes the rest of the path, slashes included).
func rjdRoute(ops []rjdOp, method, path string) (string, map[string]string) {
	for _, op := range ops {
		if op.Method != method {
			continue
		}
		if params, ok := rjdMatch(op.URI, path); ok {
			return op.Name, params
		}
	}
	return "", nil
}

func rjdMatch(template, path string) (map[string]string, bool) {
	open := strings.LastIndex(template, "{")
	if open < 0 || !strings.HasSuffix(template, "+}") {
		return connectPathParams(template, path)
	}
	prefix := template[:open]
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok || rest == "" || strings.Contains(prefix, "{") {
		return nil, false
	}
	value, err := url.PathUnescape(rest)
	if err != nil {
		return nil, false
	}
	return map[string]string{template[open+1 : len(template)-2]: value}, true
}

// rjdDecode reads the body (the caller has already bounded Content-Length),
// validates it against op's input shape, conforms it (unknown members are
// dropped) and binds URI and query members, so a body can't set those.
func rjdDecode(r *http.Request, model *awsmodels.Model, op string, params map[string]string, maxBody int64) (map[string]any, *rjdErr) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	in := map[string]any{}
	if err == nil && strings.TrimSpace(string(raw)) != "" {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		return nil, &rjdErr{http.StatusBadRequest, "ValidationException", "invalid JSON body"}
	}
	shapes := model.Operations[op]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		return nil, &rjdErr{http.StatusBadRequest, "ValidationException", strings.Join(problems, "; ")}
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	if cerr := cgsBindLocated(r, model, shapes.Input, params, conformed); cerr != nil {
		return nil, &rjdErr{cerr.status, "ValidationException", cerr.msg}
	}
	return conformed, nil
}

// rjdBodyOK reports whether the request declares a Content-Length within max
// (chunked bodies of unknown length are refused for every method).
func rjdBodyOK(r *http.Request, max int64) bool {
	return r.ContentLength >= 0 && r.ContentLength <= max
}

// rjdPage slices n items by an offset token and a page size (limit <= 0 means def).
func rjdPage(token string, n, limit, def int) (start, end int, next string, ok bool) {
	if token != "" {
		v, err := strconv.ParseInt(token, 10, 32)
		if err != nil || v < 0 || int(v) > n {
			return 0, 0, "", false
		}
		start = int(v)
	}
	if limit <= 0 {
		limit = def
	}
	end = min(start+limit, n)
	if end < n {
		next = strconv.Itoa(end)
	}
	return start, end, next, true
}

// rjdStr, rjdMap, rjdList and rjdInt read conformed input without unchecked
// type assertions.
func rjdStr(m map[string]any, k string) string { v, _ := m[k].(string); return v }

func rjdMap(m map[string]any, k string) map[string]any { v, _ := m[k].(map[string]any); return v }

func rjdList(m map[string]any, k string) []any { v, _ := m[k].([]any); return v }

func rjdInt(m map[string]any, k string) int {
	v, _ := m[k].(float64)
	if v < 0 || v > 1<<30 {
		return 0
	}
	return int(v)
}

func rjdStrings(m map[string]any, k string) []string {
	var out []string
	for _, v := range rjdList(m, k) {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
