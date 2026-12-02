package server

import (
	"fmt"
	"sort"
	"strings"
)

// AWS Agent Registry data plane (agent-registry): discovery reads the
// approved revision of each record in a READY registry, as kept by the
// control plane (agentregistrycontrol*.go), which also hosts the router.

const (
	agrMaxFilterNodes = 50
	agrMaxFilterDepth = 5
	agrMaxSearchTerms = 8
	agrMaxSearchText  = 16 << 10 // bytes of each descriptor's data that keyword search reads
)

// discoverable returns a READY registry's approved revisions in order.
func (st *agrcStore) discoverable(ref string) (*agrcRegistry, []map[string]any, *agrcErr) {
	reg := st.registries[agrcRegistryID(ref)]
	if reg == nil || reg.status != "READY" && reg.status != "UPDATING" {
		return nil, nil, agrcNotFound("registry %s does not exist", ref)
	}
	var out []map[string]any
	for _, rec := range reg.agrcRecords() {
		if rec.approved != nil {
			out = append(out, rec.approved)
		}
	}
	return reg, out, nil
}

func (s *Server) agrBatchGet(req agrcRequest) (map[string]any, *agrcErr) {
	st := s.agentRegistry
	defer st.lock()()
	records, errs := []any{}, []any{}
	for _, raw := range rjdList(req.in, "entries") {
		entry, _ := raw.(map[string]any)
		regRef := rjdStr(entry, "registryId")
		reg, approved, err := st.discoverable(regRef)
		if err != nil {
			return nil, err
		}
		byID := map[string]map[string]any{}
		for _, a := range approved {
			byID[rjdStr(a, "recordId")] = a
		}
		for _, ref := range rjdStrings(entry, "recordIds") {
			inReg, id := agrcRecordRef(ref)
			if a := byID[id]; a != nil && (inReg == "" || inReg == reg.id) {
				records = append(records, a)
				continue
			}
			errs = append(errs, map[string]any{"registryId": regRef, "recordId": ref, "errorCode": "RESOURCE_NOT_FOUND",
				"message": fmt.Sprintf("record %s is not discoverable in registry %s", ref, reg.id)})
		}
	}
	return map[string]any{"registryRecords": records, "errors": errs}, nil
}

func (s *Server) agrList(req agrcRequest) (map[string]any, *agrcErr) {
	filters := map[string][]string{}
	for _, raw := range rjdList(req.in, "filters") {
		f, _ := raw.(map[string]any)
		filters[rjdStr(f, "name")] = append(filters[rjdStr(f, "name")], rjdStrings(f, "values")...)
	}
	st := s.agentRegistry
	defer st.lock()()
	_, approved, err := st.discoverable(rjdStr(req.in, "registryId"))
	if err != nil {
		return nil, err
	}
	var items []any
	for _, a := range approved {
		if !agrcMatches(filters, "recordType", rjdStr(a, "recordType")) || !agrHasDescriptorType(filters, a) {
			continue
		}
		summary := agrcCopy(a)
		delete(summary, "descriptors")
		delete(summary, "customMetadata")
		delete(summary, "artifact")
		items = append(items, summary)
	}
	return agrcPageOut(items, "registryRecords", req.in, 100)
}

func agrHasDescriptorType(filters map[string][]string, a map[string]any) bool {
	want, ok := filters["descriptorType"]
	if !ok {
		return true
	}
	for _, t := range rjdStrings(a, "descriptorTypes") {
		for _, w := range want {
			if strings.EqualFold(t, w) {
				return true
			}
		}
	}
	return false
}

// agrSearchText is what a keyword search matches: names, descriptions and
// descriptor data, lower-cased.
func agrSearchText(a map[string]any) (title, body string) {
	title = strings.ToLower(rjdStr(a, "name") + " " + rjdStr(a, "displayName"))
	var b strings.Builder
	b.WriteString(strings.ToLower(rjdStr(a, "description")))
	for _, raw := range rjdMap(a, "descriptors") {
		d, _ := raw.(map[string]any)
		b.WriteByte(' ')
		data := rjdStr(d, "data")
		b.WriteString(strings.ToLower(data[:min(len(data), agrMaxSearchText)]))
	}
	return title, b.String()
}

func (s *Server) agrSearch(req agrcRequest) (map[string]any, *agrcErr) {
	searchType := rjdStr(req.in, "searchType")
	if searchType == "" {
		searchType = "HYBRID"
	}
	filter := rjdMap(req.in, "filters")
	if err := agrCheckFilter(filter, 0, new(int)); err != nil {
		return nil, err
	}
	terms := strings.Fields(strings.ToLower(rjdStr(req.in, "searchQuery")))
	if len(terms) > agrMaxSearchTerms {
		terms = terms[:agrMaxSearchTerms]
	}
	st := s.agentRegistry
	defer st.lock()()
	ids := rjdStrings(req.in, "registryIds")
	_, approved, err := st.discoverable(ids[0])
	if err != nil {
		return nil, err
	}
	type hit struct {
		rec   map[string]any
		score int
	}
	var hits []hit
	for _, a := range approved {
		if !agrEval(filter, a) {
			continue
		}
		title, body := agrSearchText(a)
		score := 0
		for _, t := range terms {
			score += 3*strings.Count(title, t) + min(strings.Count(body, t), 100)
		}
		if len(terms) == 0 || score > 0 {
			hits = append(hits, hit{a, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	limit := 20
	if searchType == "KEYWORD" {
		limit = 1000
	}
	items := make([]any, 0, min(len(hits), limit))
	for _, h := range hits[:min(len(hits), limit)] {
		items = append(items, h.rec)
	}
	out, perr := agrcPageOut(items, "registryRecords", req.in, 50)
	if perr != nil {
		return nil, perr
	}
	out["searchType"] = searchType
	return out, nil
}

// agrCheckFilter validates a metadata filter: $and/$or over field
// conditions using $eq, $ne or $in, bounded in depth and size.
func agrCheckFilter(expr map[string]any, depth int, nodes *int) *agrcErr {
	if depth > agrMaxFilterDepth {
		return agrcInvalid("filters nest deeper than %d levels", agrMaxFilterDepth)
	}
	for key, v := range expr {
		if *nodes++; *nodes > agrMaxFilterNodes {
			return agrcInvalid("filters have more than %d conditions", agrMaxFilterNodes)
		}
		switch {
		case key == "$and" || key == "$or":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return agrcInvalid("%s takes a non-empty list of filters", key)
			}
			for _, item := range list {
				sub, ok := item.(map[string]any)
				if !ok {
					return agrcInvalid("%s takes a list of filter objects", key)
				}
				if err := agrCheckFilter(sub, depth+1, nodes); err != nil {
					return err
				}
			}
		case key == "name" || key == "recordType" || key == "descriptorType" || strings.HasPrefix(key, "customMetadata."):
			cond, ok := v.(map[string]any)
			if !ok || len(cond) != 1 {
				return agrcInvalid("filter on %s takes one of $eq, $ne or $in", key)
			}
			for op, arg := range cond {
				switch op {
				case "$eq", "$ne":
					if !agrScalar(arg) {
						return agrcInvalid("%s on %s takes a string or boolean", op, key)
					}
				case "$in":
					list, ok := arg.([]any)
					if !ok || len(list) > 100 {
						return agrcInvalid("$in on %s takes a list of at most 100 values", key)
					}
					for _, item := range list {
						if !agrScalar(item) {
							return agrcInvalid("$in on %s takes strings or booleans", key)
						}
					}
				default:
					return agrcInvalid("unknown filter operator %s", op)
				}
			}
		default:
			return agrcInvalid("%s is not a filterable field", key)
		}
	}
	return nil
}

func agrScalar(v any) bool {
	switch v.(type) {
	case string, bool:
		return true
	}
	return false
}

// agrField reads a filterable field of a discoverable record.
func agrField(a map[string]any, key string) []any {
	if meta, ok := strings.CutPrefix(key, "customMetadata."); ok {
		if v, ok := rjdMap(a, "customMetadata")[meta]; ok {
			return []any{v}
		}
		return nil
	}
	if key == "descriptorType" {
		return rjdList(a, "descriptorTypes")
	}
	return []any{a[key]}
}

// agrEval evaluates a filter checked by agrCheckFilter (fields are ANDed).
func agrEval(expr map[string]any, a map[string]any) bool {
	for key, v := range expr {
		switch key {
		case "$and", "$or":
			list, _ := v.([]any)
			matched := false
			for _, item := range list {
				sub, _ := item.(map[string]any)
				ok := agrEval(sub, a)
				if key == "$and" && !ok {
					return false
				}
				matched = matched || ok
			}
			if key == "$or" && !matched {
				return false
			}
		default:
			cond, _ := v.(map[string]any)
			values := agrField(a, key)
			for op, arg := range cond {
				hit := false
				for _, val := range values {
					switch op {
					case "$eq", "$ne":
						hit = hit || val == arg
					case "$in":
						list, _ := arg.([]any)
						for _, x := range list {
							hit = hit || val == x
						}
					}
				}
				if (op == "$ne") == hit {
					return false
				}
			}
		}
	}
	return true
}
