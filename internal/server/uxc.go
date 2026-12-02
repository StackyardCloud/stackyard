package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS User Experience Customization: REST JSON, signed uxc. One set of
// console customizations per account: an account color, and the services and
// Regions the console shows. Regions are checked against the EC2 store's
// Region list and services against ListServices.

const uxcMaxBody = 64 << 10

type uxcStore struct {
	mu       sync.Mutex
	color    string
	services []string
	regions  []string
}

func newUXCStore() *uxcStore { return &uxcStore{color: "none"} }

// uxcServices are the console service identifiers UpdateAccountCustomizations
// accepts in visibleServices.
// ponytail: fixed catalog of common console services; extend when a caller needs another.
var uxcServices = []string{
	"acm", "apigateway", "athena", "backup", "bedrock", "billing", "cloudformation", "cloudfront", "cloudtrail",
	"cloudwatch", "codebuild", "codecommit", "codedeploy", "codepipeline", "cognito", "config", "dynamodb", "ec2",
	"ecr", "ecs", "efs", "eks", "elasticache", "elasticbeanstalk", "events", "glue", "guardduty", "iam", "kinesis",
	"kms", "lambda", "organizations", "rds", "redshift", "route53", "s3", "sagemaker", "secretsmanager",
	"securityhub", "ses", "sns", "sqs", "ssm", "states", "support", "vpc", "waf",
}

func (s *Server) handleUXCRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "uxc" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "uxc.")) {
		return false
	}
	if !rjdBodyOK(r, uxcMaxBody) {
		respondUXCError(w, http.StatusBadRequest, "ValidationException", fmt.Sprintf("request body must declare a Content-Length of at most %d bytes", uxcMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "uxc"); !ok {
		respondUXCError(w, status, code, msg)
		return true
	}
	op, params := rjdRoute(uxcOperations, r.Method, rawRequestPath(r))
	if op == "" {
		respondUXCError(w, http.StatusNotFound, "UnknownOperationException", "unknown operation "+r.Method+" "+r.URL.Path)
		return true
	}
	model := awsmodels.UXCModel()
	in, derr := rjdDecode(r, model, op, params, uxcMaxBody)
	if derr != nil {
		respondUXCError(w, derr.status, derr.code, derr.msg)
		return true
	}
	var out map[string]any
	switch op {
	case "GetAccountCustomizations":
		out = s.uxc.shape()
	case "ListServices":
		out, derr = uxcListServices(rjdStr(in, "nextToken"), rjdInt(in, "maxResults"))
	case "UpdateAccountCustomizations":
		out, derr = s.uxcUpdate(in)
	}
	if derr != nil {
		respondUXCError(w, derr.status, derr.code, derr.msg)
		return true
	}
	body, _ := json.Marshal(model.Conform(model.Operations[op].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondUXCError(w http.ResponseWriter, status int, code, msg string) {
	body, _ := json.Marshal(map[string]string{"message": msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", code)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func uxcInvalid(format string, args ...any) *rjdErr {
	return &rjdErr{http.StatusBadRequest, "ValidationException", fmt.Sprintf(format, args...)}
}

func (st *uxcStore) shape() map[string]any {
	st.mu.Lock()
	defer st.mu.Unlock()
	return map[string]any{"accountColor": st.color, "visibleServices": c9AnyStrings(st.services), "visibleRegions": c9AnyStrings(st.regions)}
}

// uxcToken encodes a page offset; the model wants tokens of 32+ characters.
func uxcToken(offset int) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("uxc-services-offset:%010d", offset)))
}

func uxcListServices(token string, limit int) (map[string]any, *rjdErr) {
	offset := ""
	if token != "" {
		raw, err := base64.StdEncoding.DecodeString(token)
		rest, ok := strings.CutPrefix(string(raw), "uxc-services-offset:")
		if err != nil || !ok {
			return nil, uxcInvalid("invalid nextToken")
		}
		n, perr := strconv.ParseInt(rest, 10, 32)
		if perr != nil {
			return nil, uxcInvalid("invalid nextToken")
		}
		offset = strconv.Itoa(int(n))
	}
	start, end, next, ok := rjdPage(offset, len(uxcServices), limit, 1000)
	if !ok {
		return nil, uxcInvalid("invalid nextToken")
	}
	out := map[string]any{"services": c9AnyStrings(uxcServices[start:end])}
	if next != "" {
		n, _ := strconv.Atoi(next)
		out["nextToken"] = uxcToken(n)
	}
	return out, nil
}

func (s *Server) uxcUpdate(in map[string]any) (map[string]any, *rjdErr) {
	known := map[string]bool{}
	for _, svc := range uxcServices {
		known[svc] = true
	}
	_, setServices := in["visibleServices"]
	services := uxcDedupe(rjdStrings(in, "visibleServices"))
	for _, svc := range services {
		if !known[svc] {
			return nil, uxcInvalid("visibleServices: %s is not a service ListServices returns", svc)
		}
	}
	_, setRegions := in["visibleRegions"]
	regions := uxcDedupe(rjdStrings(in, "visibleRegions"))
	// The EC2 store is read before the UXC lock is taken.
	for _, region := range regions {
		if len(s.ec2.DescribeRegions([]string{region})) != 1 {
			return nil, uxcInvalid("visibleRegions: %s is not a valid Region", region)
		}
	}
	st := s.uxc
	st.mu.Lock()
	if color := rjdStr(in, "accountColor"); color != "" {
		st.color = color
	}
	if setServices {
		st.services = services
	}
	if setRegions {
		st.regions = regions
	}
	st.mu.Unlock()
	return st.shape(), nil
}

func uxcDedupe(items []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range items {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
