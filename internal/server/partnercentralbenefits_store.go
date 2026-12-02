package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Partner Central Benefits state. The benefit catalog is built in (the same
// benefits in the AWS and Sandbox catalogs); applications go
// PENDING_SUBMISSION -> (submit) IN_REVIEW -> APPROVED after pcbenReviewDelay,
// or ACTION_REQUIRED when no partner contact is named. Approval allocates one
// benefit allocation per fulfillment type.

const (
	pcbenMaxApps       = 500
	pcbenMaxTags       = 200
	pcbenMaxResources  = 10
	pcbenMaxAmendments = 50
	pcbenMaxDetails    = 16 << 10 // bytes of BenefitApplicationDetails JSON
	pcbenReviewDelay   = 3 * time.Second
	pcbenAllocLifetime = 365 * 24 * time.Hour
)

var pcbenCatalogs = []string{"AWS", "Sandbox"}

type pcbenBenefit struct {
	id, name, desc, program string
	types                   []string
	amount                  string // per allocation, USD
	active                  bool
	required                []string // BenefitApplicationDetails keys the request schema requires
}

var pcbenBenefits = []pcbenBenefit{
	{id: "ben-mapmigrate0001", name: "MAP migration credits", desc: "Migration Acceleration Program credits and cash for qualified migrations.",
		program: "MAP", types: []string{"CREDITS", "CASH"}, amount: "25000", active: true, required: []string{"ProjectName", "EstimatedArr"}},
	{id: "ben-poccredits0001", name: "Proof of concept credits", desc: "Credits for a customer proof of concept.",
		program: "POC", types: []string{"CREDITS"}, amount: "10000", active: true, required: []string{"ProjectName", "CustomerName"}},
	{id: "ben-mdfcashfund001", name: "Marketing development funds", desc: "Cash for joint marketing campaigns.",
		program: "MDF", types: []string{"CASH"}, amount: "5000", active: true, required: []string{"CampaignName"}},
	{id: "ben-trainaccess001", name: "Partner training access", desc: "Access to partner training and certification vouchers.",
		program: "TRAINING", types: []string{"ACCESS"}, amount: "0", active: true},
	{id: "ben-legacyisv00001", name: "Legacy ISV credits", desc: "Retired ISV credits program.",
		program: "ISV_ACCELERATE", types: []string{"CREDITS"}, amount: "1000", active: false},
}

type pcbenApp struct {
	id, arn, catalog, benefitID, name, desc string
	types                                   []string
	details                                 map[string]any
	status, stage, reason, reasonCode       string
	revision                                int
	created, updated, reviewAt              time.Time
	resources                               []string
	contacts, files                         []any
	createToken, updateToken, amendToken    string
}

type pcbenAlloc struct {
	id, arn, catalog, appID, benefitID, name, typ, status string
	created, expires                                      time.Time
}

type pcbenStore struct {
	mu     sync.Mutex
	apps   map[string]*pcbenApp
	allocs map[string]*pcbenAlloc
	tags   map[string]map[string]string // resource ARN -> tags
	tokens map[string]string            // catalog|create token -> application ID
}

func newPartnerCentralBenefitsStore() *pcbenStore {
	return &pcbenStore{apps: map[string]*pcbenApp{}, allocs: map[string]*pcbenAlloc{},
		tags: map[string]map[string]string{}, tokens: map[string]string{}}
}

func pcbenArn(catalog, kind, id string) string {
	return fmt.Sprintf("arn:aws:partnercentral:%s:%s:catalog/%s/%s/%s", pcbenRegion, pcbenAccount, catalog, kind, id)
}

func pcbenCatalog(in map[string]any) (string, *pcbenErr) {
	c := pcbenStr(in, "Catalog")
	if !pcbenContains(pcbenCatalogs, c) {
		return "", pcbenInvalid("Catalog must be AWS or Sandbox")
	}
	return c, nil
}

func pcbenFindBenefit(identifier string) *pcbenBenefit {
	id := pcbenIdentifier(identifier)
	for i := range pcbenBenefits {
		if pcbenBenefits[i].id == id {
			return &pcbenBenefits[i]
		}
	}
	return nil
}

// advanceLocked settles reviews that are due and expires allocations.
func (st *pcbenStore) advanceLocked(now time.Time) {
	for _, a := range st.apps {
		if a.status != "IN_REVIEW" || now.Before(a.reviewAt) {
			continue
		}
		a.updated = a.reviewAt
		if len(a.contacts) == 0 {
			a.status, a.stage = "ACTION_REQUIRED", "Action required"
			a.reason, a.reasonCode = "Name a partner contact for this application.", "MISSING_PARTNER_CONTACT"
			continue
		}
		a.status, a.stage, a.reason, a.reasonCode = "APPROVED", "Approved", "", ""
		for _, typ := range a.types {
			id := pcbenID("benalloc-", 14)
			b := pcbenFindBenefit(a.benefitID)
			st.allocs[id] = &pcbenAlloc{id: id, arn: pcbenArn(a.catalog, "benefit-allocation", id), catalog: a.catalog,
				appID: a.id, benefitID: a.benefitID, name: b.name + " allocation", typ: typ, status: "ACTIVE",
				created: a.reviewAt, expires: a.reviewAt.Add(pcbenAllocLifetime)}
		}
	}
	for _, al := range st.allocs {
		if al.status == "ACTIVE" && !now.Before(al.expires) {
			al.status = "INACTIVE"
		}
	}
}

func (st *pcbenStore) appLocked(catalog, identifier string) (*pcbenApp, *pcbenErr) {
	a := st.apps[pcbenIdentifier(identifier)]
	if a == nil || a.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != a.arn) {
		return nil, pcbenNotFound("benefit application %s not found", identifier)
	}
	return a, nil
}

func pcbenRevision(a *pcbenApp, in map[string]any) *pcbenErr {
	if rev := pcbenStr(in, "Revision"); rev != fmt.Sprint(a.revision) {
		return pcbenConflict("revision %s is not the current revision %d of %s", rev, a.revision, a.id)
	}
	return nil
}

func pcbenAppRef(a *pcbenApp) map[string]any {
	return map[string]any{"Id": a.id, "Arn": a.arn, "Revision": fmt.Sprint(a.revision)}
}

// pcbenApplyContent copies the editable members of a create or update input.
func pcbenApplyContent(a *pcbenApp, in map[string]any, now time.Time) *pcbenErr {
	if v, ok := in["BenefitApplicationDetails"]; ok {
		d, isMap := v.(map[string]any)
		if !isMap {
			return pcbenInvalid("BenefitApplicationDetails must be an object")
		}
		if raw, _ := json.Marshal(d); len(raw) > pcbenMaxDetails {
			return pcbenInvalid("BenefitApplicationDetails must be at most %d bytes", pcbenMaxDetails)
		}
		a.details, _ = pcbenCopyJSON(d).(map[string]any)
	}
	if v := pcbenStr(in, "Name"); v != "" {
		a.name = v
	}
	if v := pcbenStr(in, "Description"); v != "" {
		a.desc = v
	}
	if _, ok := in["PartnerContacts"]; ok {
		a.contacts, _ = pcbenCopyJSON(pcbenList(in, "PartnerContacts")).([]any)
	}
	if _, ok := in["FileDetails"]; ok {
		files := make([]any, 0, len(pcbenList(in, "FileDetails")))
		for _, f := range pcbenList(in, "FileDetails") {
			fm, _ := f.(map[string]any)
			uri := pcbenStr(fm, "FileURI")
			name := uri[strings.LastIndex(uri, "/")+1:]
			typ := pcbenFileType(name)
			if name == "" || typ == "" {
				return pcbenInvalid("FileDetails: %s is not a supported document (pdf, doc, docx, xlsx, pptx, png, jpeg, svg or csv)", uri)
			}
			files = append(files, map[string]any{"FileURI": uri, "BusinessUseCase": pcbenStr(fm, "BusinessUseCase"), "FileName": name,
				"FileType": typ, "FileStatus": "AVAILABLE", "CreatedBy": pcbenAccount, "CreatedAt": pcbenEpoch(now)})
		}
		a.files = files
	}
	return nil
}

func pcbenFileType(name string) string {
	ext := strings.ToLower(name[strings.LastIndex(name, ".")+1:])
	return map[string]string{
		"pdf": "application/pdf", "doc": "application/msword", "png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg",
		"svg": "image/svg+xml", "csv": "text/csv",
		"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	}[ext]
}

func pcbenTagsIn(in map[string]any, key string) (map[string]string, *pcbenErr) {
	out := map[string]string{}
	for _, t := range pcbenList(in, key) {
		tm, _ := t.(map[string]any)
		k := pcbenStr(tm, "Key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, pcbenInvalid("tag keys can't start with aws:")
		}
		out[k] = pcbenStr(tm, "Value")
	}
	return out, nil
}

// ---- handlers ----

func (s *Server) pcbenCreate(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcbenCatalog(in)
	if err != nil {
		return nil, err
	}
	b := pcbenFindBenefit(pcbenStr(in, "BenefitIdentifier"))
	if b == nil {
		return nil, pcbenNotFound("benefit %s not found", pcbenStr(in, "BenefitIdentifier"))
	}
	if !b.active {
		return nil, pcbenConflict("benefit %s is not accepting applications", b.id)
	}
	types := pcbenStrings(in, "FulfillmentTypes")
	if len(types) == 0 {
		types = b.types
	}
	for _, t := range types {
		if !pcbenContains(b.types, t) {
			return nil, pcbenInvalid("benefit %s is not fulfilled as %s", b.id, t)
		}
	}
	tags, err := pcbenTagsIn(in, "Tags")
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	st.advanceLocked(req.now)
	tokenKey := catalog + "|" + pcbenStr(in, "ClientToken")
	if id, ok := st.tokens[tokenKey]; ok {
		if a := st.apps[id]; a != nil && a.benefitID == b.id {
			return pcbenAppRef(a), nil
		}
		return nil, pcbenConflict("ClientToken was already used for a different request")
	}
	if len(st.apps) >= pcbenMaxApps {
		return nil, pcbenQuota("at most %d benefit applications are allowed", pcbenMaxApps)
	}
	id := pcbenID("benappl-", 14)
	a := &pcbenApp{id: id, arn: pcbenArn(catalog, "benefit-application", id), catalog: catalog, benefitID: b.id,
		name: b.name, types: types, details: map[string]any{}, status: "PENDING_SUBMISSION", stage: "Draft",
		revision: 1, created: req.now, updated: req.now, resources: pcbenStrings(in, "AssociatedResources"),
		createToken: pcbenStr(in, "ClientToken")}
	if err := pcbenApplyContent(a, in, req.now); err != nil {
		return nil, err
	}
	st.apps[id] = a
	st.tokens[tokenKey] = id
	if len(tags) > 0 {
		st.tags[a.arn] = tags
	}
	return pcbenAppRef(a), nil
}

func (s *Server) pcbenUpdate(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		if tok := pcbenStr(req.in, "ClientToken"); tok == a.updateToken {
			return nil // a retry of the update that made this revision
		}
		if err := pcbenRevision(a, req.in); err != nil {
			return err
		}
		if a.status != "PENDING_SUBMISSION" && a.status != "ACTION_REQUIRED" {
			return pcbenConflict("application %s is %s; only PENDING_SUBMISSION or ACTION_REQUIRED applications can be updated", a.id, a.status)
		}
		next := *a
		if err := pcbenApplyContent(&next, req.in, req.now); err != nil {
			return err
		}
		*a = next
		a.updateToken = pcbenStr(req.in, "ClientToken")
		a.revision++
		a.updated = req.now
		return nil
	}, true)
}

func (s *Server) pcbenSubmit(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		if a.status != "PENDING_SUBMISSION" && a.status != "ACTION_REQUIRED" {
			return pcbenConflict("application %s is %s and can't be submitted", a.id, a.status)
		}
		b := pcbenFindBenefit(a.benefitID)
		if !b.active {
			return pcbenConflict("benefit %s is not accepting applications", b.id)
		}
		var missing []any
		for _, k := range b.required {
			if _, ok := a.details[k]; !ok {
				missing = append(missing, map[string]any{"Name": "BenefitApplicationDetails." + k, "Message": "required by benefit " + b.id})
			}
		}
		if len(missing) > 0 {
			e := pcbenInvalid("BenefitApplicationDetails is missing fields the benefit requires")
			e.extra = map[string]any{"Reason": "BUSINESS_VALIDATION_FAILED", "FieldList": missing}
			return e
		}
		a.status, a.stage, a.reason, a.reasonCode = "IN_REVIEW", "Submitted", "", ""
		a.reviewAt = req.now.Add(pcbenReviewDelay)
		a.updated = req.now
		a.revision++
		return nil
	}, false)
}

func (s *Server) pcbenRecall(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		if a.status != "IN_REVIEW" {
			return pcbenConflict("application %s is %s; only IN_REVIEW applications can be recalled", a.id, a.status)
		}
		a.status, a.stage, a.reason, a.reasonCode = "PENDING_SUBMISSION", "Draft", pcbenStr(req.in, "Reason"), "RECALLED"
		a.updated = req.now
		a.revision++
		return nil
	}, false)
}

func (s *Server) pcbenCancel(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		switch a.status {
		case "CANCELED":
			return nil
		case "APPROVED", "REJECTED":
			return pcbenConflict("application %s is %s and can't be canceled", a.id, a.status)
		}
		a.status, a.stage, a.reason, a.reasonCode = "CANCELED", "Canceled", pcbenStr(req.in, "Reason"), "CANCELED_BY_PARTNER"
		a.updated = req.now
		a.revision++
		return nil
	}, false)
}

func (s *Server) pcbenAmend(req pcbenRequest) (map[string]any, *pcbenErr) {
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		if tok := pcbenStr(req.in, "ClientToken"); tok == a.amendToken {
			return nil
		}
		if err := pcbenRevision(a, req.in); err != nil {
			return err
		}
		switch a.status {
		case "IN_REVIEW", "ACTION_REQUIRED", "APPROVED":
		default:
			return pcbenConflict("application %s is %s; only submitted applications can be amended (use UpdateBenefitApplication for drafts)", a.id, a.status)
		}
		amendments := pcbenList(req.in, "Amendments")
		if len(amendments) == 0 || len(amendments) > pcbenMaxAmendments {
			return pcbenInvalid("Amendments must hold 1 to %d entries", pcbenMaxAmendments)
		}
		next := *a
		next.details, _ = pcbenCopyJSON(a.details).(map[string]any)
		for _, am := range amendments {
			m, _ := am.(map[string]any)
			path, value := pcbenStr(m, "FieldPath"), pcbenStr(m, "NewValue")
			switch {
			case path == "Name" && value != "" && len(value) <= 255:
				next.name = value
			case path == "Description" && value != "" && len(value) <= 1000:
				next.desc = value
			case strings.HasPrefix(path, "BenefitApplicationDetails.") && len(path) > len("BenefitApplicationDetails."):
				next.details[strings.TrimPrefix(path, "BenefitApplicationDetails.")] = value
			default:
				return pcbenInvalid("FieldPath %q can't be amended (Name, Description or BenefitApplicationDetails.<field>)", path)
			}
		}
		if raw, _ := json.Marshal(next.details); len(raw) > pcbenMaxDetails {
			return pcbenInvalid("BenefitApplicationDetails must be at most %d bytes", pcbenMaxDetails)
		}
		*a = next
		if a.status == "ACTION_REQUIRED" {
			a.status, a.stage, a.reason, a.reasonCode = "IN_REVIEW", "Submitted", "", ""
			a.reviewAt = req.now.Add(pcbenReviewDelay)
		}
		a.amendToken = pcbenStr(req.in, "ClientToken")
		a.revision++
		a.updated = req.now
		return nil
	}, false)
}

func (s *Server) pcbenAssociate(req pcbenRequest) (map[string]any, *pcbenErr) {
	req.in["Identifier"] = req.in["BenefitApplicationIdentifier"]
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		arn := pcbenStr(req.in, "ResourceArn")
		if a.status == "CANCELED" || a.status == "REJECTED" {
			return pcbenConflict("application %s is %s", a.id, a.status)
		}
		if pcbenContains(a.resources, arn) {
			return nil
		}
		if len(a.resources) >= pcbenMaxResources {
			return pcbenQuota("an application can have at most %d associated resources", pcbenMaxResources)
		}
		a.resources = append(append([]string{}, a.resources...), arn)
		a.revision++
		a.updated = req.now
		return nil
	}, true)
}

func (s *Server) pcbenDisassociate(req pcbenRequest) (map[string]any, *pcbenErr) {
	req.in["Identifier"] = req.in["BenefitApplicationIdentifier"]
	return s.pcbenMutate(req, func(a *pcbenApp) *pcbenErr {
		arn := pcbenStr(req.in, "ResourceArn")
		if !pcbenContains(a.resources, arn) {
			return pcbenNotFound("%s is not associated with application %s", arn, a.id)
		}
		kept := make([]string, 0, len(a.resources))
		for _, r := range a.resources {
			if r != arn {
				kept = append(kept, r)
			}
		}
		a.resources = kept
		a.revision++
		a.updated = req.now
		return nil
	}, true)
}

// pcbenMutate runs fn on the identified application under the store lock;
// withRef returns the application's Id/Arn/Revision.
func (s *Server) pcbenMutate(req pcbenRequest, fn func(*pcbenApp) *pcbenErr, withRef bool) (map[string]any, *pcbenErr) {
	catalog, err := pcbenCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	st.advanceLocked(req.now)
	a, err := st.appLocked(catalog, pcbenStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	if err := fn(a); err != nil {
		return nil, err
	}
	if withRef {
		return pcbenAppRef(a), nil
	}
	return map[string]any{}, nil
}

func pcbenBenefitOut(catalog string, b *pcbenBenefit) map[string]any {
	return map[string]any{"Id": b.id, "Catalog": catalog,
		"Arn":  fmt.Sprintf("arn:aws:partnercentral:%s::catalog/%s/benefit/%s", pcbenRegion, catalog, b.id),
		"Name": b.name, "Description": b.desc, "Programs": []any{b.program}, "FulfillmentTypes": pcbenAnyStrings(b.types),
		"Status": map[bool]string{true: "ACTIVE", false: "INACTIVE"}[b.active]}
}

func (s *Server) pcbenGetBenefit(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcbenCatalog(req.in)
	if err != nil {
		return nil, err
	}
	b := pcbenFindBenefit(pcbenStr(req.in, "Identifier"))
	if b == nil {
		return nil, pcbenNotFound("benefit %s not found", pcbenStr(req.in, "Identifier"))
	}
	out := pcbenBenefitOut(catalog, b)
	props := map[string]any{}
	for _, k := range b.required {
		props[k] = map[string]any{"type": "string"}
	}
	out["BenefitRequestSchema"] = map[string]any{"type": "object", "required": pcbenAnyStrings(b.required), "properties": props}
	return out, nil
}

func (s *Server) pcbenListBenefits(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcbenCatalog(req.in)
	if err != nil {
		return nil, err
	}
	programs, types, statuses := pcbenStrings(req.in, "Programs"), pcbenStrings(req.in, "FulfillmentTypes"), pcbenStrings(req.in, "Status")
	var items []any
	for i := range pcbenBenefits {
		b := &pcbenBenefits[i]
		out := pcbenBenefitOut(catalog, b)
		if (len(programs) > 0 && !pcbenContains(programs, b.program)) || !pcbenAnyOf(types, b.types) ||
			(len(statuses) > 0 && !pcbenContains(statuses, out["Status"].(string))) {
			continue
		}
		items = append(items, out)
	}
	return pcbenPageOut(req.in, items, "BenefitSummaries")
}

// pcbenAnyOf reports whether want is empty or shares an item with have.
func pcbenAnyOf(want, have []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, w := range want {
		if pcbenContains(have, w) {
			return true
		}
	}
	return false
}

func pcbenPageOut(in map[string]any, items []any, key string) (map[string]any, *pcbenErr) {
	start, end, next, err := pcbenPage(pcbenStr(in, "NextToken"), len(items), pcbenInt(in, "MaxResults", 50))
	if err != nil {
		return nil, err
	}
	return map[string]any{key: append([]any{}, items[start:end]...), "NextToken": next}, nil
}

func pcbenAppOut(a *pcbenApp) map[string]any {
	b := pcbenFindBenefit(a.benefitID)
	return map[string]any{"Id": a.id, "Arn": a.arn, "Catalog": a.catalog, "BenefitId": a.benefitID, "Name": a.name,
		"Description": a.desc, "FulfillmentTypes": pcbenAnyStrings(a.types), "BenefitApplicationDetails": pcbenCopyJSON(a.details),
		"Programs": []any{b.program}, "Status": a.status, "Stage": a.stage, "StatusReason": a.reason,
		"StatusReasonCode": a.reasonCode, "StatusReasonCodes": pcbenReasonCodes(a.reasonCode),
		"CreatedAt": pcbenEpoch(a.created), "UpdatedAt": pcbenEpoch(a.updated), "Revision": fmt.Sprint(a.revision),
		"AssociatedResources": pcbenAnyStrings(a.resources), "PartnerContacts": pcbenCopyJSON(a.contacts),
		"FileDetails": pcbenCopyJSON(a.files)}
}

func pcbenReasonCodes(code string) any {
	if code == "" {
		return nil
	}
	return []any{code}
}

func (s *Server) pcbenGetApplication(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcbenCatalog(req.in)
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	st.advanceLocked(req.now)
	a, err := st.appLocked(catalog, pcbenStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	out := pcbenAppOut(a)
	for k, v := range out {
		if v == "" {
			delete(out, k)
		}
	}
	return out, nil
}

func (s *Server) pcbenListApplications(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcbenCatalog(in)
	if err != nil {
		return nil, err
	}
	benefits := pcbenStrings(in, "BenefitIdentifiers")
	for i, b := range benefits {
		benefits[i] = pcbenIdentifier(b)
	}
	arns := pcbenStrings(in, "AssociatedResourceArns")
	for _, r := range pcbenList(in, "AssociatedResources") {
		rm, _ := r.(map[string]any)
		if v := pcbenStr(rm, "ResourceArn"); v != "" {
			arns = append(arns, v)
		}
		if v := pcbenStr(rm, "ResourceIdentifier"); v != "" {
			arns = append(arns, v)
		}
	}
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	st.advanceLocked(req.now)
	apps := st.sortedAppsLocked(catalog)
	var items []any
	for _, a := range apps {
		b := pcbenFindBenefit(a.benefitID)
		if (len(benefits) > 0 && !pcbenContains(benefits, a.benefitID)) ||
			(len(pcbenStrings(in, "Programs")) > 0 && !pcbenContains(pcbenStrings(in, "Programs"), b.program)) ||
			!pcbenAnyOf(pcbenStrings(in, "FulfillmentTypes"), a.types) ||
			(len(pcbenStrings(in, "Status")) > 0 && !pcbenContains(pcbenStrings(in, "Status"), a.status)) ||
			(len(pcbenStrings(in, "Stages")) > 0 && !pcbenContains(pcbenStrings(in, "Stages"), a.stage)) ||
			!pcbenResourceMatch(arns, a.resources) {
			continue
		}
		details := map[string]any{}
		for k, v := range a.details {
			if str, ok := v.(string); ok {
				details[k] = str
			} else if raw, err := json.Marshal(v); err == nil {
				details[k] = string(raw)
			}
		}
		items = append(items, map[string]any{"Catalog": a.catalog, "Name": a.name, "Id": a.id, "Arn": a.arn,
			"BenefitId": a.benefitID, "Programs": []any{b.program}, "FulfillmentTypes": pcbenAnyStrings(a.types),
			"Status": a.status, "Stage": a.stage, "CreatedAt": pcbenEpoch(a.created), "UpdatedAt": pcbenEpoch(a.updated),
			"BenefitApplicationDetails": details, "AssociatedResources": pcbenAnyStrings(a.resources)})
	}
	return pcbenPageOut(in, items, "BenefitApplicationSummaries")
}

// pcbenResourceMatch reports whether want is empty or names one of have
// (by ARN or by the ARN's trailing identifier).
func pcbenResourceMatch(want, have []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, h := range have {
		for _, w := range want {
			if w == h || w == h[strings.LastIndex(h, "/")+1:] {
				return true
			}
		}
	}
	return false
}

func (st *pcbenStore) sortedAppsLocked(catalog string) []*pcbenApp {
	var out []*pcbenApp
	for _, a := range st.apps {
		if a.catalog == catalog {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].created.Equal(out[j].created) {
			return out[i].created.Before(out[j].created)
		}
		return out[i].id < out[j].id
	})
	return out
}

func pcbenMoney(amount string) map[string]any {
	return map[string]any{"Amount": amount, "CurrencyCode": "USD"}
}

func pcbenAllocOut(al *pcbenAlloc) map[string]any {
	b := pcbenFindBenefit(al.benefitID)
	detail := map[string]any{}
	issuance := map[string]any{"IssuanceId": "iss-" + strings.TrimPrefix(al.id, "benalloc-"), "IssuanceAmount": pcbenMoney(b.amount),
		"IssuedAt": pcbenEpoch(al.created)}
	switch al.typ {
	case "CREDITS":
		detail["CreditDetails"] = map[string]any{"AllocatedAmount": pcbenMoney(b.amount), "IssuedAmount": pcbenMoney(b.amount),
			"Codes": []any{map[string]any{"AwsAccountId": pcbenAccount, "Value": pcbenMoney(b.amount),
				"AwsCreditCode": "PC" + strings.ToUpper(strings.TrimPrefix(al.id, "benalloc-")), "Status": al.status,
				"IssuedAt": pcbenEpoch(al.created), "ExpiresAt": pcbenEpoch(al.expires)}}}
	case "CASH":
		detail["DisbursementDetails"] = map[string]any{"DisbursedAmount": pcbenMoney(b.amount), "IssuanceDetails": issuance}
	case "ACCESS":
		detail["AccessDetails"] = map[string]any{"Description": "Access granted to " + b.name}
	}
	return map[string]any{"Id": al.id, "Catalog": al.catalog, "Arn": al.arn, "Name": al.name, "Description": b.desc,
		"Status": al.status, "BenefitApplicationId": al.appID, "BenefitId": al.benefitID, "FulfillmentType": al.typ,
		"ApplicableBenefitIds": []any{al.benefitID}, "FulfillmentDetail": detail, "CreatedAt": pcbenEpoch(al.created),
		"UpdatedAt": pcbenEpoch(al.created), "StartsAt": pcbenEpoch(al.created), "ExpiresAt": pcbenEpoch(al.expires)}
}

func (s *Server) pcbenGetAllocation(req pcbenRequest) (map[string]any, *pcbenErr) {
	catalog, err := pcbenCatalog(req.in)
	if err != nil {
		return nil, err
	}
	identifier := pcbenStr(req.in, "Identifier")
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	st.advanceLocked(req.now)
	al := st.allocs[pcbenIdentifier(identifier)]
	if al == nil || al.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != al.arn) {
		return nil, pcbenNotFound("benefit allocation %s not found", identifier)
	}
	return pcbenAllocOut(al), nil
}

func (s *Server) pcbenListAllocations(req pcbenRequest) (map[string]any, *pcbenErr) {
	in := req.in
	catalog, err := pcbenCatalog(in)
	if err != nil {
		return nil, err
	}
	var benefits, apps []string
	for _, b := range pcbenStrings(in, "BenefitIdentifiers") {
		benefits = append(benefits, pcbenIdentifier(b))
	}
	for _, a := range pcbenStrings(in, "BenefitApplicationIdentifiers") {
		apps = append(apps, pcbenIdentifier(a))
	}
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	st.advanceLocked(req.now)
	all := make([]*pcbenAlloc, 0, len(st.allocs))
	for _, al := range st.allocs {
		if al.catalog == catalog {
			all = append(all, al)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].created.Equal(all[j].created) {
			return all[i].created.Before(all[j].created)
		}
		return all[i].id < all[j].id
	})
	var items []any
	for _, al := range all {
		if (len(benefits) > 0 && !pcbenContains(benefits, al.benefitID)) || (len(apps) > 0 && !pcbenContains(apps, al.appID)) ||
			!pcbenAnyOf(pcbenStrings(in, "FulfillmentTypes"), []string{al.typ}) ||
			(len(pcbenStrings(in, "Status")) > 0 && !pcbenContains(pcbenStrings(in, "Status"), al.status)) {
			continue
		}
		items = append(items, map[string]any{"Id": al.id, "Catalog": al.catalog, "Arn": al.arn, "Status": al.status,
			"Name": al.name, "BenefitId": al.benefitID, "BenefitApplicationId": al.appID, "FulfillmentTypes": []any{al.typ},
			"CreatedAt": pcbenEpoch(al.created), "ExpiresAt": pcbenEpoch(al.expires), "ApplicableBenefitIds": []any{al.benefitID}})
	}
	return pcbenPageOut(in, items, "BenefitAllocationSummaries")
}

// taggableLocked reports whether arn names a stored application or allocation.
func (st *pcbenStore) taggableLocked(arn string) bool {
	id := arn[strings.LastIndex(arn, "/")+1:]
	if a := st.apps[id]; a != nil && a.arn == arn {
		return true
	}
	al := st.allocs[id]
	return al != nil && al.arn == arn
}

func (s *Server) pcbenTagResource(req pcbenRequest) (map[string]any, *pcbenErr) {
	arn := pcbenStr(req.in, "resourceArn")
	tags := map[string]string{}
	for _, t := range pcbenList(req.in, "tags") {
		tm, _ := t.(map[string]any)
		if strings.HasPrefix(strings.ToLower(pcbenStr(tm, "Key")), "aws:") {
			return nil, pcbenInvalid("tag keys can't start with aws:")
		}
		tags[pcbenStr(tm, "Key")] = pcbenStr(tm, "Value")
	}
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.taggableLocked(arn) {
		return nil, pcbenNotFound("resource %s not found", arn)
	}
	merged := map[string]string{}
	for k, v := range st.tags[arn] {
		merged[k] = v
	}
	for k, v := range tags {
		merged[k] = v
	}
	if len(merged) > pcbenMaxTags {
		return nil, pcbenQuota("a resource can have at most %d tags", pcbenMaxTags)
	}
	st.tags[arn] = merged
	return map[string]any{}, nil
}

func (s *Server) pcbenUntagResource(req pcbenRequest) (map[string]any, *pcbenErr) {
	arn := pcbenStr(req.in, "resourceArn")
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.taggableLocked(arn) {
		return nil, pcbenNotFound("resource %s not found", arn)
	}
	kept := map[string]string{}
	for k, v := range st.tags[arn] {
		if !pcbenContains(pcbenStrings(req.in, "tagKeys"), k) {
			kept[k] = v
		}
	}
	st.tags[arn] = kept
	return map[string]any{}, nil
}

func (s *Server) pcbenListTags(req pcbenRequest) (map[string]any, *pcbenErr) {
	arn := pcbenStr(req.in, "resourceArn")
	st := s.partnerCentralBenefits
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.taggableLocked(arn) {
		return nil, pcbenNotFound("resource %s not found", arn)
	}
	return map[string]any{"tags": pcbenTagList(st.tags[arn], "Key", "Value")}, nil
}

// pcbenTagList renders tags sorted by key with the given member names.
func pcbenTagList(tags map[string]string, keyName, valueName string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{keyName: k, valueName: tags[k]})
	}
	return out
}
