package server

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Sustainability: REST JSON, signed sustainability. Estimates are derived
// deterministically from what Stackyard is running: every running EC2
// instance, S3 bucket and DynamoDB table contributes a fixed hourly carbon
// and water footprint from its launch/creation time until now. The figures
// are then split into scopes, bucketed by period and grouped by account,
// Region and service. The same state always yields the same numbers.

const (
	sustMaxBody      = 64 << 10
	sustMaxPeriods   = 120
	sustMaxResources = 5000
	sustModelVersion = "v1.0.0"
	sustAccount      = "123456789012"
	sustRegion       = "us-east-1"
)

// sustFootprint is one resource's hourly footprint over [start, now).
type sustFootprint struct {
	service       string
	start         time.Time
	carbonPerHour float64 // MTCO2e, location-based total
	waterPerHour  float64 // m3
}

// Hourly rates per resource kind.
// ponytail: flat per-resource rates; size-aware rates when someone needs them.
var sustRates = map[string][2]float64{
	"AmazonEC2":      {0.00004, 0.00007},
	"AmazonS3":       {0.000001, 0.000002},
	"AmazonDynamoDB": {0.000002, 0.000003},
}

// Scope shares of the location-based total; market-based scope 2 is reduced
// by renewable energy matching.
var sustScopeShare = map[string]float64{
	"TOTAL_SCOPE_1_CARBON_EMISSIONS":     0.02,
	"TOTAL_SCOPE_2_LBM_CARBON_EMISSIONS": 0.58,
	"TOTAL_SCOPE_3_LBM_CARBON_EMISSIONS": 0.40,
	"TOTAL_SCOPE_2_MBM_CARBON_EMISSIONS": 0.58 * 0.25,
	"TOTAL_SCOPE_3_MBM_CARBON_EMISSIONS": 0.40,
	"TOTAL_LBM_CARBON_EMISSIONS":         1,
	"TOTAL_MBM_CARBON_EMISSIONS":         0.02 + 0.58*0.25 + 0.40,
}

var sustEmissionTypes = []string{
	"TOTAL_LBM_CARBON_EMISSIONS", "TOTAL_MBM_CARBON_EMISSIONS", "TOTAL_SCOPE_1_CARBON_EMISSIONS",
	"TOTAL_SCOPE_2_LBM_CARBON_EMISSIONS", "TOTAL_SCOPE_2_MBM_CARBON_EMISSIONS",
	"TOTAL_SCOPE_3_LBM_CARBON_EMISSIONS", "TOTAL_SCOPE_3_MBM_CARBON_EMISSIONS",
}

func (s *Server) handleSustainabilityRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	hint := sigV4ServiceHint(r)
	if hint != "sustainability" && !(hint == "" && strings.HasPrefix(strings.ToLower(r.Host), "sustainability.")) {
		return false
	}
	if !rjdBodyOK(r, sustMaxBody) {
		respondSustError(w, sustInvalid("request body must declare a Content-Length of at most %d bytes", sustMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "sustainability"); !ok {
		respondSustError(w, &rjdErr{status, code, msg})
		return true
	}
	op, params := rjdRoute(sustOperations, r.Method, rawRequestPath(r))
	if op == "" {
		respondSustError(w, &rjdErr{http.StatusNotFound, "UnknownOperationException", "unknown operation " + r.Method + " " + r.URL.Path})
		return true
	}
	model := awsmodels.SustainabilityModel()
	in, derr := rjdDecode(r, model, op, params, sustMaxBody)
	if derr != nil {
		respondSustError(w, derr)
		return true
	}
	water := strings.Contains(op, "Water")
	var out map[string]any
	if strings.HasSuffix(op, "DimensionValues") {
		out, derr = s.sustDimensionValues(in)
	} else {
		out, derr = s.sustEstimate(in, water)
	}
	if derr != nil {
		respondSustError(w, derr)
		return true
	}
	body, _ := json.Marshal(model.Conform(model.Operations[op].Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func respondSustError(w http.ResponseWriter, e *rjdErr) {
	body, _ := json.Marshal(map[string]string{"Message": e.msg})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func sustInvalid(format string, args ...any) *rjdErr {
	return &rjdErr{http.StatusBadRequest, "ValidationException", fmt.Sprintf(format, args...)}
}

// sustFootprints reads the resources Stackyard is running, one store at a time.
func (s *Server) sustFootprints() []sustFootprint {
	var out []sustFootprint
	add := func(service string, start time.Time) {
		if len(out) < sustMaxResources {
			rate := sustRates[service]
			out = append(out, sustFootprint{service: service, start: start.UTC(), carbonPerHour: rate[0], waterPerHour: rate[1]})
		}
	}
	for _, res := range s.ec2.DescribeInstances(nil) {
		for _, inst := range res.Instances {
			if inst.StateName == "running" {
				add("AmazonEC2", inst.LaunchTime)
			}
		}
	}
	for _, b := range s.s3.ListBuckets() {
		add("AmazonS3", b.CreatedAt)
	}
	start := ""
	for page := 0; page < sustMaxResources/100; page++ {
		names, last, err := s.dynamodb.ListTables(100, start)
		if err != nil {
			break
		}
		for _, name := range names {
			if desc, derr := s.dynamodb.DescribeTable(name); derr == nil {
				add("AmazonDynamoDB", desc.CreationDateTime)
			}
		}
		if last == "" {
			break
		}
		start = last
	}
	return out
}

func (f sustFootprint) dims() map[string]string {
	return map[string]string{"USAGE_ACCOUNT_ID": sustAccount, "REGION": sustRegion, "SERVICE": f.service}
}

// sustHours is how many hours of [from, to) the resource ran (until now).
func (f sustFootprint) hours(from, to, now time.Time) float64 {
	if to.After(now) {
		to = now
	}
	if f.start.After(from) {
		from = f.start
	}
	if !to.After(from) {
		return 0
	}
	return to.Sub(from).Hours()
}

func sustTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case float64:
		if t < 0 || t > 1e11 {
			return time.Time{}, false
		}
		return time.Unix(int64(t), 0).UTC(), true
	case string:
		parsed, err := cgsParseTime(t)
		return parsed, err == nil
	}
	return time.Time{}, false
}

func sustPeriod(in map[string]any) (time.Time, time.Time, *rjdErr) {
	tp := rjdMap(in, "TimePeriod")
	start, ok1 := sustTime(tp["Start"])
	end, ok2 := sustTime(tp["End"])
	if !ok1 || !ok2 {
		return start, end, sustInvalid("TimePeriod Start and End must be timestamps")
	}
	if !end.After(start) {
		return start, end, sustInvalid("TimePeriod End must be after Start")
	}
	return start, end, nil
}

// sustBuckets splits [start, end) into the granularity's calendar or fiscal
// periods, clipped to the requested range.
func sustBuckets(start, end time.Time, granularity string, fiscalStart int) ([][2]time.Time, *rjdErr) {
	months, offset := 1, 0
	switch granularity {
	case "QUARTERLY_CALENDAR":
		months = 3
	case "QUARTERLY_FISCAL":
		months, offset = 3, fiscalStart-1
	case "YEARLY_CALENDAR":
		months = 12
	case "YEARLY_FISCAL":
		months, offset = 12, fiscalStart-1
	}
	// The first boundary at or before start: months since year 0 aligned to
	// the period length and fiscal offset.
	idx := start.Year()*12 + int(start.Month()) - 1 - offset
	idx -= ((idx % months) + months) % months
	var out [][2]time.Time
	for cur := idx; ; cur += months {
		from := sustMonth(cur + offset)
		to := sustMonth(cur + offset + months)
		if !from.Before(end) {
			break
		}
		if len(out) == sustMaxPeriods {
			return nil, sustInvalid("the time period spans more than %d %s periods", sustMaxPeriods, strings.ToLower(granularity))
		}
		out = append(out, [2]time.Time{sustMaxTime(from, start), sustMinTime(to, end)})
	}
	return out, nil
}

func sustMonth(idx int) time.Time {
	return time.Date(idx/12, time.Month(idx%12+1), 1, 0, 0, 0, 0, time.UTC)
}

func sustMaxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func sustMinTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// sustFilter reports whether the resource passes FilterBy.Dimensions.
func sustFilter(f sustFootprint, filter map[string]any) bool {
	dims := f.dims()
	for dim, raw := range rjdMap(filter, "Dimensions") {
		values, _ := raw.([]any)
		if len(values) == 0 {
			continue
		}
		match := false
		for _, v := range values {
			if s, _ := v.(string); s == dims[dim] {
				match = true
			}
		}
		if !match {
			return false
		}
	}
	return true
}

func sustRound(v float64) float64 { return math.Round(v*1e15) / 1e15 }

func (s *Server) sustEstimate(in map[string]any, water bool) (map[string]any, *rjdErr) {
	start, end, err := sustPeriod(in)
	if err != nil {
		return nil, err
	}
	granularity := rjdStr(in, "Granularity")
	if granularity == "" {
		granularity = "MONTHLY"
	}
	fiscal := rjdInt(rjdMap(in, "GranularityConfiguration"), "FiscalYearStartMonth")
	if fiscal == 0 {
		fiscal = 1
	}
	buckets, err := sustBuckets(start, end, granularity, fiscal)
	if err != nil {
		return nil, err
	}
	groupBy := uxcDedupe(rjdStrings(in, "GroupBy"))
	types := uxcDedupe(rjdStrings(in, "EmissionsTypes"))
	if water {
		types = uxcDedupe(rjdStrings(in, "AllocationTypes"))
		if len(types) == 0 {
			types = []string{"TOTAL_WATER_WITHDRAWALS"}
		}
	} else if len(types) == 0 {
		types = sustEmissionTypes
	}
	now := time.Now().UTC()
	var resources []sustFootprint
	for _, f := range s.sustFootprints() {
		if sustFilter(f, rjdMap(in, "FilterBy")) {
			resources = append(resources, f)
		}
	}
	var results []any
	for _, b := range buckets {
		totals := map[string]float64{}
		groups := map[string]map[string]any{}
		if len(groupBy) == 0 {
			totals[""] = 0
			groups[""] = map[string]any{}
		}
		for _, f := range resources {
			h := f.hours(b[0], b[1], now)
			if h == 0 {
				continue
			}
			dims, key := f.dims(), ""
			values := map[string]any{}
			for _, g := range groupBy {
				values[g] = dims[g]
				key += g + "=" + dims[g] + ";"
			}
			groups[key] = values
			if water {
				totals[key] += h * f.waterPerHour
			} else {
				totals[key] += h * f.carbonPerHour
			}
		}
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			values := map[string]any{}
			for _, t := range types {
				if water {
					values[t] = map[string]any{"Value": sustRound(totals[k]), "Unit": "m3"}
				} else {
					values[t] = map[string]any{"Value": sustRound(totals[k] * sustScopeShare[t]), "Unit": "MTCO2e"}
				}
			}
			item := map[string]any{
				"TimePeriod":       map[string]any{"Start": c9Epoch(b[0]), "End": c9Epoch(b[1])},
				"DimensionsValues": groups[k], "ModelVersion": sustModelVersion,
			}
			if water {
				item["AllocationValues"] = values
			} else {
				item["EmissionsValues"] = values
			}
			results = append(results, item)
		}
	}
	return sustPageOut(results, in)
}

func (s *Server) sustDimensionValues(in map[string]any) (map[string]any, *rjdErr) {
	start, end, err := sustPeriod(in)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	seen := map[string]bool{}
	var results []any
	resources := s.sustFootprints()
	for _, dim := range uxcDedupe(rjdStrings(in, "Dimensions")) {
		var values []string
		for _, f := range resources {
			v := f.dims()[dim]
			if f.hours(start, end, now) > 0 && !seen[dim+"\x00"+v] {
				seen[dim+"\x00"+v] = true
				values = append(values, v)
			}
		}
		sort.Strings(values)
		for _, v := range values {
			results = append(results, map[string]any{"Dimension": dim, "Value": v})
		}
	}
	return sustPageOut(results, in)
}

func sustPageOut(results []any, in map[string]any) (map[string]any, *rjdErr) {
	startIdx, endIdx, next, ok := rjdPage(rjdStr(in, "NextToken"), len(results), rjdInt(in, "MaxResults"), 5000)
	if !ok {
		return nil, sustInvalid("invalid NextToken")
	}
	out := map[string]any{"Results": append([]any{}, results[startIdx:endIdx]...)}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
