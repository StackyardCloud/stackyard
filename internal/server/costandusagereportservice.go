package server

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Cost and Usage Report Service: awsJson1_1, X-Amz-Target
// AWSOrigamiServiceGatewayService.*, signed cur, served through c9Serve
// (cloud9.go) ahead of the cost-management router. Report definitions must
// name a bucket in Stackyard S3 (and, if set, an existing billing view);
// each report's status follows its bucket: SUCCESS while the bucket exists,
// ERROR_NO_BUCKET once it is gone. S3 and Billing are consulted with this
// store's lock released.

const (
	curTargetPrefix = "AWSOrigamiServiceGatewayService."
	curMaxReports   = 50
	curMaxTags      = 200
)

var curAPI = &c9JSONAPI{
	prefix: curTargetPrefix, signing: "cur", host: "cur.", contentType: "application/x-amz-json-1.1",
	invalidCode: "ValidationException", model: awsmodels.CostAndUsageReportServiceModel,
}

func init() {
	curAPI.handlers = map[string]c9Handler{
		"DeleteReportDefinition":    (*Server).curDeleteReport,
		"DescribeReportDefinitions": (*Server).curDescribeReports,
		"ListTagsForResource":       (*Server).curListTags,
		"ModifyReportDefinition":    (*Server).curModifyReport,
		"PutReportDefinition":       (*Server).curPutReport,
		"TagResource":               (*Server).curTagResource,
		"UntagResource":             (*Server).curUntagResource,
	}
}

func (s *Server) handleCostAndUsageReportJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.c9Serve(w, r, curAPI, curOperationByName)
}

func curInvalid(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusBadRequest, "ValidationException", format, args...)
}

type curReport struct {
	def     map[string]any // conformed ReportDefinition without ReportStatus; replaced, never mutated
	tags    map[string]string
	created time.Time
}

type curStore struct {
	mu      sync.Mutex
	reports map[string]*curReport
}

func newCostAndUsageReportStore() *curStore { return &curStore{reports: map[string]*curReport{}} }

// curDefinition reads and checks a ReportDefinition, then confirms its
// bucket (and billing view) exist. It takes the S3 and Billing locks, so
// callers must not hold the CUR lock.
func (s *Server) curDefinition(in map[string]any) (map[string]any, *c9Err) {
	def, _ := deepCopyAny(c9Map(in, "ReportDefinition")).(map[string]any)
	if def == nil {
		return nil, curInvalid("ReportDefinition is required.")
	}
	delete(def, "ReportStatus")
	format, compression := c9Str(def, "Format"), c9Str(def, "Compression")
	if (format == "Parquet") != (compression == "Parquet") {
		return nil, curInvalid("Format %s can't be used with compression %s.", format, compression)
	}
	artifacts := c9Strings(def, "AdditionalArtifacts")
	for _, a := range artifacts {
		switch {
		case a == "ATHENA" && len(artifacts) > 1:
			return nil, curInvalid("ATHENA can't be combined with other additional artifacts.")
		case a == "ATHENA" && (format != "Parquet" || c9Str(def, "ReportVersioning") != "OVERWRITE_REPORT"):
			return nil, curInvalid("ATHENA needs Parquet reports with OVERWRITE_REPORT versioning.")
		case a != "ATHENA" && format != "textORcsv":
			return nil, curInvalid("%s needs textORcsv reports.", a)
		}
	}
	if strings.HasSuffix(c9Str(def, "S3Prefix"), "/") {
		return nil, curInvalid("S3Prefix can't end with /.")
	}
	if _, err := s.s3.GetBucket(c9Str(def, "S3Bucket")); err != nil {
		return nil, curInvalid("Failed to verify customer bucket permission: bucket %s doesn't exist.", c9Str(def, "S3Bucket"))
	}
	if view := c9Str(def, "BillingViewArn"); view != "" && !s.billing.viewExists(view) {
		return nil, curInvalid("Billing view %s doesn't exist.", view)
	}
	return def, nil
}

func (s *Server) curPutReport(req c9Request) (map[string]any, *c9Err) {
	def, err := s.curDefinition(req.in)
	if err != nil {
		return nil, err
	}
	tags, err := curRetag(nil, c9List(req.in, "Tags"), nil)
	if err != nil {
		return nil, err
	}
	name := c9Str(def, "ReportName")
	st := s.costAndUsageReports
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.reports[name] != nil {
		return nil, c9Errorf(http.StatusBadRequest, "DuplicateReportNameException", "A report named %s already exists.", name)
	}
	if len(st.reports) >= curMaxReports {
		return nil, c9Errorf(http.StatusBadRequest, "ReportLimitReachedException", "The account already has %d reports.", curMaxReports)
	}
	st.reports[name] = &curReport{def: def, tags: tags, created: time.Now().UTC()}
	return map[string]any{}, nil
}

func (s *Server) curModifyReport(req c9Request) (map[string]any, *c9Err) {
	name := c9Str(req.in, "ReportName")
	def, err := s.curDefinition(req.in)
	if err != nil {
		return nil, err
	}
	if c9Str(def, "ReportName") != name {
		return nil, curInvalid("A report can't be renamed.")
	}
	st := s.costAndUsageReports
	st.mu.Lock()
	defer st.mu.Unlock()
	rep := st.reports[name]
	if rep == nil {
		return nil, curInvalid("Report %s doesn't exist.", name)
	}
	rep.def = def
	return map[string]any{}, nil
}

func (s *Server) curDeleteReport(req c9Request) (map[string]any, *c9Err) {
	name := c9Str(req.in, "ReportName")
	st := s.costAndUsageReports
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.reports[name] == nil {
		return nil, curInvalid("Report %s doesn't exist.", name)
	}
	delete(st.reports, name)
	return map[string]any{"ResponseMessage": "Report " + name + " deleted."}, nil
}

func (s *Server) curDescribeReports(req c9Request) (map[string]any, *c9Err) {
	type snap struct {
		def     map[string]any
		created time.Time
	}
	st := s.costAndUsageReports
	st.mu.Lock()
	names := billSortedKeys(st.reports)
	start, end, next, err := c9Page(c9Str(req.in, "NextToken"), len(names), 5, "ValidationException")
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	page := make([]snap, 0, end-start)
	for _, n := range names[start:end] {
		rep := st.reports[n]
		def, _ := deepCopyAny(rep.def).(map[string]any)
		page = append(page, snap{def, rep.created})
	}
	st.mu.Unlock()
	// Bucket checks run with the CUR lock released.
	items := make([]any, 0, len(page))
	for _, p := range page {
		status := map[string]any{"lastStatus": "SUCCESS", "lastDelivery": p.created.Format("20060102T150405Z")}
		if _, err := s.s3.GetBucket(c9Str(p.def, "S3Bucket")); err != nil {
			status = map[string]any{"lastStatus": "ERROR_NO_BUCKET"}
		}
		p.def["ReportStatus"] = status
		items = append(items, p.def)
	}
	return map[string]any{"ReportDefinitions": items, "NextToken": next}, nil
}

// ---- tags ----

func curRetag(cur map[string]string, add []any, remove []string) (map[string]string, *c9Err) {
	next := make(map[string]string, len(cur)+len(add))
	for k, v := range cur {
		next[k] = v
	}
	for _, t := range add {
		tm, _ := t.(map[string]any)
		k := c9Str(tm, "Key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, curInvalid("Tag keys starting with aws: are reserved.")
		}
		next[k] = c9Str(tm, "Value")
	}
	for _, k := range remove {
		delete(next, k)
	}
	if len(next) > curMaxTags {
		return nil, curInvalid("A report can have at most %d tags.", curMaxTags)
	}
	return next, nil
}

func (s *Server) curTagResource(req c9Request) (map[string]any, *c9Err) {
	return s.curTag(c9Str(req.in, "ReportName"), c9List(req.in, "Tags"), nil)
}

func (s *Server) curUntagResource(req c9Request) (map[string]any, *c9Err) {
	return s.curTag(c9Str(req.in, "ReportName"), nil, c9Strings(req.in, "TagKeys"))
}

func (s *Server) curTag(name string, add []any, remove []string) (map[string]any, *c9Err) {
	st := s.costAndUsageReports
	st.mu.Lock()
	defer st.mu.Unlock()
	rep := st.reports[name]
	if rep == nil {
		return nil, c9Errorf(http.StatusBadRequest, "ResourceNotFoundException", "Report %s doesn't exist.", name)
	}
	next, err := curRetag(rep.tags, add, remove)
	if err != nil {
		return nil, err
	}
	rep.tags = next
	return map[string]any{}, nil
}

func (s *Server) curListTags(req c9Request) (map[string]any, *c9Err) {
	name := c9Str(req.in, "ReportName")
	st := s.costAndUsageReports
	st.mu.Lock()
	defer st.mu.Unlock()
	rep := st.reports[name]
	if rep == nil {
		return nil, c9Errorf(http.StatusBadRequest, "ResourceNotFoundException", "Report %s doesn't exist.", name)
	}
	return map[string]any{"Tags": c9TagList(rep.tags, "Key", "Value")}, nil
}
