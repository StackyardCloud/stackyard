package server

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Partner Central Revenue Measurement: rpc-v2-cbor only (cbor_rpc.go),
// service PartnerCentralRevenueMeasurement, signed partnercentral (the AWS
// CLI signs it with SigV4a). Revenue attributions and Marketplace revenue
// shares are revisioned: every update names the revision it was based on,
// gets REVISION_MISMATCH when that isn't the latest, and stores a new one
// that Get can still read by number (the last pcrmMaxRevisions are kept).
//
// Allocations of a revenue attribution are written by allocation tasks:
// StartRevenueAttributionAllocationsTask queues CREATE/UPDATE records, the
// task runs IN_PROGRESS -> COMPLETE (or FAILED when no record applied), and
// records that can't apply are reported in its ErrorDetailList. Applying a
// task makes a new attribution revision. Products and OFFER entities are
// resolved against the Marketplace Discovery catalog
// (marketplacediscovery_catalog.go). Marketplace revenue shares and their
// allocations are in partnercentralrevenuemeasurement_shares.go.

const (
	pcrmDefaultDelay   = 2 * time.Second
	pcrmMaxResources   = 200 // attributions, and shares, per store
	pcrmMaxAllocations = 1000
	pcrmMaxRevisions   = 20
	pcrmMaxTags        = 50
	pcrmDefaultPage    = 50
	pcrmDateLayout     = "2006-01-02"
)

var pcrmAPI = &cborAPI{
	service: "PartnerCentralRevenueMeasurement", namespace: "com.amazonaws.partnercentralrevenuemeasurement", signing: "partnercentral",
	host: "partnercentral-prm.", messageKey: "Message", invalid: pcrmInvalid, model: awsmodels.PartnerCentralRevenueMeasurementModel,
}

func init() {
	pcrmAPI.handlers = map[string]cborHandler{
		"CreateMarketplaceRevenueShare":           (*Server).pcrmCreateShare,
		"CreateMarketplaceRevenueShareAllocation": (*Server).pcrmCreateShareAllocation,
		"CreateRevenueAttribution":                (*Server).pcrmCreateAttribution,
		"GetMarketplaceRevenueShare":              (*Server).pcrmGetShare,
		"GetMarketplaceRevenueShareAllocation":    (*Server).pcrmGetShareAllocation,
		"GetRevenueAttribution":                   (*Server).pcrmGetAttribution,
		"GetRevenueAttributionAllocation":         (*Server).pcrmGetAllocation,
		"GetRevenueAttributionAllocationsTask":    (*Server).pcrmGetTask,
		"ListMarketplaceRevenueShareAllocations":  (*Server).pcrmListShareAllocations,
		"ListMarketplaceRevenueShares":            (*Server).pcrmListShares,
		"ListRevenueAttributionAllocations":       (*Server).pcrmListAllocations,
		"ListRevenueAttributions":                 (*Server).pcrmListAttributions,
		"ListTagsForResource":                     (*Server).pcrmListTags,
		"StartRevenueAttributionAllocationsTask":  (*Server).pcrmStartTask,
		"TagResource":                             (*Server).pcrmTagResource,
		"UntagResource":                           (*Server).pcrmUntagResource,
		"UpdateMarketplaceRevenueShare":           (*Server).pcrmUpdateShare,
		"UpdateMarketplaceRevenueShareAllocation": (*Server).pcrmUpdateShareAllocation,
		"UpdateRevenueAttribution":                (*Server).pcrmUpdateAttribution,
	}
}

func (s *Server) handlePartnerCentralRevenueMeasurementRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.cborServe(w, r, pcrmAPI)
}

func pcrmInvalid(msg string) *cborErr {
	return cborErrorf(http.StatusBadRequest, "ValidationException", "%s", msg).with("Reason", "REQUEST_VALIDATION_FAILED")
}

func pcrmBusiness(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusBadRequest, "ValidationException", format, args...).with("Reason", "BUSINESS_VALIDATION_FAILED")
}

func pcrmNotFound(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusNotFound, "ResourceNotFoundException", format, args...)
}

func pcrmConflict(reason, format string, args ...any) *cborErr {
	return cborErrorf(http.StatusConflict, "ConflictException", format, args...).with("Reason", reason)
}

func pcrmQuota(format string, args ...any) *cborErr {
	return cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", format, args...)
}

func pcrmTokenConflict() *cborErr {
	return pcrmConflict("CONFLICT_CLIENT_TOKEN", "the client token was already used for a different request")
}

type pcrmAttrRevision struct {
	number      int64
	description string
	context     map[string]any
	modified    time.Time
}

type pcrmAllocation struct {
	id, entityType, entityID, entityName, customer, percent, from, until, status string
	revision                                                                     int64
	created, modified                                                            time.Time
}

type pcrmTask struct {
	id, status, description string
	records                 []map[string]any
	errors                  []any
	started, ended, due     time.Time
}

type pcrmAttribution struct {
	id, arn, catalog, name, tenancy, productID string
	revisions                                  []pcrmAttrRevision // oldest first; the last is the latest
	created                                    time.Time
	allocations                                map[string]*pcrmAllocation
	task                                       *pcrmTask
	tags                                       map[string]string
}

type pcrmStore struct {
	mu           sync.Mutex
	delay        time.Duration
	attributions map[string]*pcrmAttribution
	shares       map[string]*pcrmShare
	tokens       cborTokens
}

func newPartnerCentralRevenueMeasurementStore() *pcrmStore {
	return &pcrmStore{delay: pcrmDefaultDelay, attributions: map[string]*pcrmAttribution{}, shares: map[string]*pcrmShare{}}
}

func pcrmArn(catalog, path string) string {
	return fmt.Sprintf("arn:aws:partnercentral:%s:%s:catalog/%s/%s", pcbenRegion, pcbenAccount, catalog, path)
}

// lock takes the store lock and runs allocation tasks that have come due.
func (st *pcrmStore) lock(now time.Time) {
	st.mu.Lock()
	for _, a := range st.attributions {
		if t := a.task; t != nil && t.status == "IN_PROGRESS" && !now.Before(t.due) {
			a.applyTaskLocked(t)
		}
	}
}

// pcrmProduct resolves a Discovery catalog product.
func pcrmProduct(id string) (*mpdiscListing, *cborErr) {
	for i := range mpdiscCatalog {
		if mpdiscCatalog[i].productID == id {
			return &mpdiscCatalog[i], nil
		}
	}
	return nil, pcrmNotFound("Marketplace product %s was not found", id)
}

// pcrmOfferName resolves an OFFER entity to its Discovery catalog offer.
func pcrmOfferName(id string) (string, bool) {
	for i := range mpdiscCatalog {
		for _, o := range mpdiscCatalog[i].offers {
			if o.id == id {
				return o.name, true
			}
		}
	}
	return "", false
}

func pcrmParseRevision(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

// pcrmPeriod checks an effective period: real dates, from before until.
func pcrmPeriod(from, until string) error {
	f, err1 := time.Parse(pcrmDateLayout, from)
	u, err2 := time.Parse(pcrmDateLayout, until)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("EffectiveFrom and EffectiveUntil must be dates (YYYY-MM-DD)")
	}
	if !u.After(f) {
		return fmt.Errorf("EffectiveUntil must be after EffectiveFrom")
	}
	return nil
}

func pcrmPercent(p string) error {
	v, err := strconv.ParseFloat(p, 64)
	if err != nil || v < 0 || v > 100 {
		return fmt.Errorf("RevenueSharePercent must be between 0 and 100")
	}
	return nil
}

func pcrmTagsIn(list []any) (map[string]string, *cborErr) {
	out := map[string]string{}
	for _, t := range list {
		tm, _ := t.(map[string]any)
		k := cborStr(tm, "Key")
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			return nil, pcrmInvalid("tag keys can't start with aws:")
		}
		out[k] = cborStr(tm, "Value")
	}
	if len(out) > pcrmMaxTags {
		return nil, pcrmInvalid(fmt.Sprintf("a resource can have at most %d tags", pcrmMaxTags))
	}
	return out, nil
}

// pcrmEffective is the span of the ACTIVE allocations' periods.
func pcrmEffective(out map[string]any, periods [][2]string) {
	from, until := "", ""
	for _, p := range periods {
		if from == "" || p[0] < from {
			from = p[0]
		}
		if p[1] > until {
			until = p[1]
		}
	}
	if from != "" {
		out["EffectiveFrom"], out["EffectiveUntil"] = from, until
	}
}

// ---- revenue attributions ----

func (a *pcrmAttribution) latest() pcrmAttrRevision { return a.revisions[len(a.revisions)-1] }

func (a *pcrmAttribution) revision(s string) (pcrmAttrRevision, *cborErr) {
	if s == "" {
		return a.latest(), nil
	}
	n, _ := pcrmParseRevision(s)
	for _, r := range a.revisions {
		if r.number == n {
			return r, nil
		}
	}
	return pcrmAttrRevision{}, pcrmNotFound("revision %s of revenue attribution %s was not found", s, a.id)
}

func (a *pcrmAttribution) addRevision(description string, context map[string]any, now time.Time) {
	next := a.latest().number + 1
	a.revisions = append(a.revisions, pcrmAttrRevision{number: next, description: description, context: context, modified: now})
	if len(a.revisions) > pcrmMaxRevisions {
		a.revisions = a.revisions[len(a.revisions)-pcrmMaxRevisions:]
	}
}

func (a *pcrmAttribution) product() map[string]any {
	if a.productID == "" {
		return nil
	}
	l, _ := pcrmProduct(a.productID)
	if l == nil {
		return map[string]any{"ProductId": a.productID}
	}
	return map[string]any{"ProductId": l.productID, "ProductCode": mpentProductCode(l.productID), "ProductName": l.name}
}

func (a *pcrmAttribution) payload(rev pcrmAttrRevision) map[string]any {
	out := map[string]any{"Arn": a.arn, "Id": a.id, "Catalog": a.catalog, "Name": a.name, "TenancyModel": a.tenancy,
		"CreatedDate": cborEpoch(a.created), "LastModifiedDate": cborEpoch(rev.modified),
		"Revision": strconv.FormatInt(rev.number, 10), "LatestRevision": strconv.FormatInt(a.latest().number, 10)}
	if rev.description != "" {
		out["Description"] = rev.description
	}
	if len(rev.context) > 0 {
		out["Context"] = pcbenCopyJSON(rev.context)
	}
	if p := a.product(); p != nil {
		out["MarketplaceProduct"] = p
	}
	var periods [][2]string
	active := 0
	for _, al := range a.allocations {
		if al.status == "ACTIVE" {
			active++
			periods = append(periods, [2]string{al.from, al.until})
		}
	}
	pcrmEffective(out, periods)
	out["TotalActiveRevenueAttributionAllocationCount"], out["TotalRevenueAttributionAllocationCount"] = active, len(a.allocations)
	return out
}

func pcrmCatalog(in map[string]any) string { return cborStr(in, "Catalog") }

// attributionLocked resolves an ID or ARN in catalog.
func (st *pcrmStore) attributionLocked(catalog, identifier string) (*pcrmAttribution, *cborErr) {
	a := st.attributions[pcbenIdentifier(identifier)]
	if a == nil || a.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != a.arn) {
		return nil, pcrmNotFound("revenue attribution %s was not found", identifier)
	}
	return a, nil
}

func (s *Server) pcrmCreateAttribution(req cborRequest) (map[string]any, *cborErr) {
	tags, err := pcrmTagsIn(cborList(req.in, "Tags"))
	if err != nil {
		return nil, err
	}
	productID := cborStr(req.in, "ProductIdentifier")
	if productID != "" {
		if _, err := pcrmProduct(productID); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	token := cborStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("CreateRevenueAttribution", token, req.in); mismatch {
		return nil, pcrmTokenConflict()
	} else if a := st.attributions[id]; hit && a != nil {
		return a.payload(a.revisions[0]), nil
	}
	if len(st.attributions) >= pcrmMaxResources {
		return nil, pcrmQuota("at most %d revenue attributions are allowed", pcrmMaxResources)
	}
	catalog := pcrmCatalog(req.in)
	for _, a := range st.attributions {
		if a.catalog == catalog && a.name == cborStr(req.in, "Name") {
			return nil, pcrmConflict("RESOURCE_ALREADY_EXISTS", "a revenue attribution named %s already exists", a.name)
		}
	}
	id := "ra-" + cborRandomID(13)
	a := &pcrmAttribution{id: id, arn: pcrmArn(catalog, "revenue-attribution/"+id), catalog: catalog, name: cborStr(req.in, "Name"),
		tenancy: cborStr(req.in, "TenancyModel"), productID: productID, created: now, tags: tags, allocations: map[string]*pcrmAllocation{},
		revisions: []pcrmAttrRevision{{number: 1, description: cborStr(req.in, "Description"),
			context: pcbenCopyJSON(cborObj(req.in, "Context")).(map[string]any), modified: now}}}
	st.attributions[id] = a
	st.tokens.remember("CreateRevenueAttribution", token, req.in, id)
	return a.payload(a.latest()), nil
}

func (s *Server) pcrmGetAttribution(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	a, err := st.attributionLocked(pcrmCatalog(req.in), cborStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	rev, err := a.revision(cborStr(req.in, "Revision"))
	if err != nil {
		return nil, err
	}
	return a.payload(rev), nil
}

func (s *Server) pcrmUpdateAttribution(req cborRequest) (map[string]any, *cborErr) {
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	a, err := st.attributionLocked(pcrmCatalog(req.in), cborStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	token := cborStr(req.in, "ClientToken")
	if _, hit, mismatch := st.tokens.lookup("UpdateRevenueAttribution", token, req.in); mismatch {
		return nil, pcrmTokenConflict()
	} else if !hit {
		if n, _ := pcrmParseRevision(cborStr(req.in, "Revision")); n != a.latest().number {
			return nil, pcrmConflict("REVISION_MISMATCH", "revision %s is not the latest revision (%d)", cborStr(req.in, "Revision"), a.latest().number)
		}
		description, context := a.latest().description, a.latest().context
		if _, ok := req.in["Description"]; ok {
			description = cborStr(req.in, "Description")
		}
		if _, ok := req.in["Context"]; ok {
			context = pcbenCopyJSON(cborObj(req.in, "Context")).(map[string]any)
		}
		a.addRevision(description, context, now)
		st.tokens.remember("UpdateRevenueAttribution", token, req.in, a.id)
	}
	latest := a.latest()
	out := map[string]any{"Id": a.id, "Arn": a.arn, "LastModifiedDate": cborEpoch(latest.modified),
		"LatestRevision": strconv.FormatInt(latest.number, 10)}
	if latest.description != "" {
		out["Description"] = latest.description
	}
	if len(latest.context) > 0 {
		out["Context"] = pcbenCopyJSON(latest.context)
	}
	return out, nil
}

// pcrmPage pages list by the call's NextToken and MaxResults.
func pcrmPage(in map[string]any, n, def int) (int, int, string, *cborErr) {
	return cborPage(cborStr(in, "NextToken"), n, cborNum(in, "MaxResults", def), pcrmInvalid)
}

func pcrmSortByModified[T any](list []T, modified func(T) time.Time, id func(T) string, descending bool) {
	sort.Slice(list, func(i, j int) bool {
		mi, mj := modified(list[i]), modified(list[j])
		if !mi.Equal(mj) {
			return mi.Before(mj) != descending
		}
		return id(list[i]) < id(list[j])
	})
}

// pcrmCreatedIn applies the CreatedAfter/CreatedBefore filters.
func pcrmCreatedIn(in map[string]any, created time.Time) bool {
	if after, ok, _ := pcbenTime(in, "CreatedAfter"); ok && !created.After(after) {
		return false
	}
	if before, ok, _ := pcbenTime(in, "CreatedBefore"); ok && !created.Before(before) {
		return false
	}
	return true
}

func pcrmContextMatches(in map[string]any, context map[string]any) bool {
	for _, f := range cborList(in, "ContextFilters") {
		fm, _ := f.(map[string]any)
		v, ok := context[cborStr(fm, "Key")].(string)
		if !ok {
			return false
		}
		if values := cborStrings(fm, "Values"); len(values) > 0 && !pcbenContains(values, v) {
			return false
		}
	}
	return true
}

func (s *Server) pcrmListAttributions(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	ids := map[string]bool{}
	for _, id := range cborStrings(req.in, "Identifiers") {
		ids[pcbenIdentifier(id)] = true
	}
	var list []*pcrmAttribution
	for _, a := range st.attributions {
		if a.catalog != pcrmCatalog(req.in) || (len(ids) > 0 && !ids[a.id]) || !pcrmCreatedIn(req.in, a.created) ||
			!pcrmContextMatches(req.in, a.latest().context) {
			continue
		}
		list = append(list, a)
	}
	pcrmSortByModified(list, func(a *pcrmAttribution) time.Time { return a.latest().modified },
		func(a *pcrmAttribution) string { return a.id }, cborStr(req.in, "SortOrder") == "DESCENDING")
	start, end, next, err := pcrmPage(req.in, len(list), pcrmDefaultPage)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, a := range list[start:end] {
		full := a.payload(a.latest())
		delete(full, "Description")
		delete(full, "Revision")
		items = append(items, full)
	}
	return map[string]any{"RevenueAttributionSummaries": items, "NextToken": next}, nil
}

// ---- revenue attribution allocations ----

func (al *pcrmAllocation) payload(a *pcrmAttribution) map[string]any {
	out := map[string]any{"RevenueAttributionAllocationId": al.id, "RevenueAttributionIdentifier": a.id, "EntityType": al.entityType,
		"EntityIdentifier": al.entityID, "CustomerAwsAccountId": al.customer, "RevenueSharePercent": al.percent,
		"EffectiveFrom": al.from, "EffectiveUntil": al.until, "Status": al.status, "CreatedDate": cborEpoch(al.created),
		"LastModifiedDate": cborEpoch(al.modified), "RevenueAttributionRevision": strconv.FormatInt(al.revision, 10),
		"RevenueAttributionLatestRevision": strconv.FormatInt(a.latest().number, 10)}
	if al.entityName != "" {
		out["EntityName"] = al.entityName
	}
	return out
}

func (t *pcrmTask) payload(a *pcrmAttribution) map[string]any {
	out := map[string]any{"TaskId": t.id, "Status": t.status, "Catalog": a.catalog, "RevenueAttributionArn": a.arn,
		"StartedAt": cborEpoch(t.started), "TotalRevenueAttributionAllocationRecords": len(t.records),
		"RevenueAttributionLatestRevision": strconv.FormatInt(a.latest().number, 10)}
	if t.description != "" {
		out["Description"] = t.description
	}
	if !t.ended.IsZero() {
		out["EndedAt"] = cborEpoch(t.ended)
	}
	if len(t.errors) > 0 {
		out["ErrorDetailList"] = pcbenCopyJSON(t.errors)
	}
	return out
}

// applyTaskLocked writes a finished task's records; those that can't apply
// become error details.
func (a *pcrmAttribution) applyTaskLocked(t *pcrmTask) {
	applied := 0
	next := a.latest().number + 1
	for _, rec := range t.records {
		code, msg, id := a.applyRecordLocked(rec, next, t.due)
		if code == "" {
			applied++
			continue
		}
		detail := map[string]any{"EntityType": cborStr(rec, "EntityType"), "EntityId": cborStr(rec, "EntityIdentifier"),
			"CustomerAwsAccountId": cborStr(rec, "CustomerAwsAccountId"), "EffectiveFrom": cborStr(rec, "EffectiveFrom"),
			"EffectiveUntil": cborStr(rec, "EffectiveUntil"), "Action": cborStr(rec, "Action"), "ErrorCode": code, "ErrorMessage": msg}
		if id != "" {
			detail["RevenueAttributionAllocationId"] = id
		}
		t.errors = append(t.errors, detail)
	}
	t.ended, t.status = t.due, "COMPLETE"
	if applied == 0 && len(t.errors) > 0 {
		t.status = "FAILED"
	}
	if applied > 0 {
		latest := a.latest()
		a.addRevision(latest.description, latest.context, t.due)
	}
}

func (a *pcrmAttribution) applyRecordLocked(rec map[string]any, revision int64, now time.Time) (code, msg, id string) {
	id = cborStr(rec, "RevenueAttributionAllocationId")
	if err := pcrmPeriod(cborStr(rec, "EffectiveFrom"), cborStr(rec, "EffectiveUntil")); err != nil {
		return "INVALID_VALUE", err.Error(), id
	}
	if err := pcrmPercent(cborStr(rec, "RevenueSharePercent")); err != nil {
		return "INVALID_VALUE", err.Error(), id
	}
	name := ""
	if cborStr(rec, "EntityType") == "OFFER" {
		var ok bool
		if name, ok = pcrmOfferName(cborStr(rec, "EntityIdentifier")); !ok {
			return "RESOURCE_NOT_FOUND", "offer " + cborStr(rec, "EntityIdentifier") + " was not found", id
		}
	}
	status := cborStr(rec, "Status")
	if status == "" {
		status = "ACTIVE"
	}
	if cborStr(rec, "Action") == "UPDATE" {
		al := a.allocations[id]
		if al == nil {
			return "RESOURCE_NOT_FOUND", "allocation " + id + " was not found", id
		}
		if al.entityType != cborStr(rec, "EntityType") || al.entityID != cborStr(rec, "EntityIdentifier") || al.customer != cborStr(rec, "CustomerAwsAccountId") {
			return "IMMUTABLE_ALLOCATION", "an allocation's entity and customer can't change", id
		}
		al.percent, al.from, al.until, al.status = cborStr(rec, "RevenueSharePercent"), cborStr(rec, "EffectiveFrom"), cborStr(rec, "EffectiveUntil"), status
		al.revision, al.modified = revision, now
		return "", "", id
	}
	if len(a.allocations) >= pcrmMaxAllocations {
		return "ALLOCATION_CAP_EXCEEDED", fmt.Sprintf("a revenue attribution can have at most %d allocations", pcrmMaxAllocations), ""
	}
	al := &pcrmAllocation{id: "alloc-" + cborRandomID(13), entityType: cborStr(rec, "EntityType"), entityID: cborStr(rec, "EntityIdentifier"),
		entityName: name, customer: cborStr(rec, "CustomerAwsAccountId"), percent: cborStr(rec, "RevenueSharePercent"),
		from: cborStr(rec, "EffectiveFrom"), until: cborStr(rec, "EffectiveUntil"), status: status, revision: revision, created: now, modified: now}
	a.allocations[al.id] = al
	return "", "", ""
}

func (s *Server) pcrmStartTask(req cborRequest) (map[string]any, *cborErr) {
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	a, err := st.attributionLocked(pcrmCatalog(req.in), cborStr(req.in, "RevenueAttributionIdentifier"))
	if err != nil {
		return nil, err
	}
	token := cborStr(req.in, "ClientToken")
	if id, hit, mismatch := st.tokens.lookup("StartRevenueAttributionAllocationsTask", token, req.in); mismatch {
		return nil, pcrmTokenConflict()
	} else if hit && a.task != nil && a.task.id == id {
		return a.task.payload(a), nil
	}
	if a.task != nil && a.task.status == "IN_PROGRESS" {
		return nil, pcrmConflict("CONCURRENT_MODIFICATION", "allocation task %s is still in progress", a.task.id)
	}
	if n, _ := pcrmParseRevision(cborStr(req.in, "RevenueAttributionRevision")); n != a.latest().number {
		return nil, pcrmConflict("REVISION_MISMATCH", "revision %s is not the latest revision (%d)", cborStr(req.in, "RevenueAttributionRevision"), a.latest().number)
	}
	var records []map[string]any
	for _, r := range cborList(req.in, "RevenueShareAllocations") {
		rm, _ := r.(map[string]any)
		if cborStr(rm, "Action") == "UPDATE" && cborStr(rm, "RevenueAttributionAllocationId") == "" {
			return nil, pcrmInvalid("UPDATE records must name a RevenueAttributionAllocationId")
		}
		records = append(records, pcbenCopyJSON(rm).(map[string]any))
	}
	a.task = &pcrmTask{id: "raatask-" + cborRandomID(13), status: "IN_PROGRESS", description: cborStr(req.in, "Description"),
		records: records, started: now, due: now.Add(st.delay)}
	st.tokens.remember("StartRevenueAttributionAllocationsTask", token, req.in, a.task.id)
	out := a.task.payload(a)
	delete(out, "RevenueAttributionLatestRevision")
	return out, nil
}

func (s *Server) pcrmGetTask(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	a, err := st.attributionLocked(pcrmCatalog(req.in), cborStr(req.in, "RevenueAttributionIdentifier"))
	if err != nil {
		return nil, err
	}
	if a.task == nil {
		return nil, pcrmNotFound("revenue attribution %s has no allocations task", a.id)
	}
	return a.task.payload(a), nil
}

func (s *Server) pcrmGetAllocation(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	a, err := st.attributionLocked(pcrmCatalog(req.in), cborStr(req.in, "RevenueAttributionIdentifier"))
	if err != nil {
		return nil, err
	}
	al := a.allocations[cborStr(req.in, "RevenueAttributionAllocationId")]
	if al == nil {
		return nil, pcrmNotFound("allocation %s was not found", cborStr(req.in, "RevenueAttributionAllocationId"))
	}
	if r := cborStr(req.in, "RevenueAttributionRevision"); r != "" {
		if n, _ := pcrmParseRevision(r); n < al.revision || n > a.latest().number {
			return nil, pcrmNotFound("allocation %s has no revision %s", al.id, r)
		}
	}
	return al.payload(a), nil
}

// pcrmPeriodFilters applies the After/Before EffectiveFrom/Until filters
// (dates compare as strings).
func pcrmPeriodFilters(in map[string]any, from, until string) bool {
	for _, f := range []struct {
		key, value string
		after      bool
	}{{"AfterEffectiveFrom", from, true}, {"BeforeEffectiveFrom", from, false}, {"AfterEffectiveUntil", until, true}, {"BeforeEffectiveUntil", until, false}} {
		bound := cborStr(in, f.key)
		if bound != "" && ((f.after && f.value < bound) || (!f.after && f.value > bound)) {
			return false
		}
	}
	return true
}

func pcrmSortByFrom[T any](list []T, from func(T) string, id func(T) string, descending bool) {
	sort.Slice(list, func(i, j int) bool {
		fi, fj := from(list[i]), from(list[j])
		if fi != fj {
			return (fi < fj) != descending
		}
		return id(list[i]) < id(list[j])
	})
}

func (s *Server) pcrmListAllocations(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	a, err := st.attributionLocked(pcrmCatalog(req.in), cborStr(req.in, "RevenueAttributionIdentifier"))
	if err != nil {
		return nil, err
	}
	types, entities, customers := cborStrings(req.in, "EntityTypeFilters"), cborStrings(req.in, "EntityIdentifierFilters"), cborStrings(req.in, "CustomerAwsAccountIdFilters")
	var list []*pcrmAllocation
	for _, al := range a.allocations {
		if (len(types) > 0 && !pcbenContains(types, al.entityType)) || (len(entities) > 0 && !pcbenContains(entities, al.entityID)) ||
			(len(customers) > 0 && !pcbenContains(customers, al.customer)) ||
			(cborStr(req.in, "StatusFilter") != "" && al.status != cborStr(req.in, "StatusFilter")) ||
			!pcrmPeriodFilters(req.in, al.from, al.until) {
			continue
		}
		list = append(list, al)
	}
	pcrmSortByFrom(list, func(al *pcrmAllocation) string { return al.from }, func(al *pcrmAllocation) string { return al.id },
		cborStr(req.in, "SortOrder") == "DESCENDING")
	start, end, next, err := pcrmPage(req.in, len(list), pcrmDefaultPage)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, al := range list[start:end] {
		items = append(items, al.payload(a))
	}
	return map[string]any{"RevenueAttributionAllocationSummaries": items, "NextToken": next}, nil
}

// ---- tags ----

func (st *pcrmStore) tagsLocked(arn string) (*map[string]string, *cborErr) {
	for _, a := range st.attributions {
		if a.arn == arn {
			return &a.tags, nil
		}
	}
	for _, sh := range st.shares {
		if sh.arn == arn {
			return &sh.tags, nil
		}
	}
	return nil, pcrmNotFound("resource %s was not found", arn)
}

func (s *Server) pcrmTagResource(req cborRequest) (map[string]any, *cborErr) {
	add, err := pcrmTagsIn(cborList(req.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	tags, err := st.tagsLocked(cborStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	merged := make(map[string]string, len(*tags)+len(add))
	for k, v := range *tags {
		merged[k] = v
	}
	for k, v := range add {
		merged[k] = v
	}
	if len(merged) > pcrmMaxTags {
		return nil, pcrmInvalid(fmt.Sprintf("a resource can have at most %d tags", pcrmMaxTags))
	}
	*tags = merged
	return map[string]any{}, nil
}

func (s *Server) pcrmUntagResource(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	tags, err := st.tagsLocked(cborStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	kept := make(map[string]string, len(*tags))
	for k, v := range *tags {
		if !pcbenContains(cborStrings(req.in, "tagKeys"), k) {
			kept[k] = v
		}
	}
	*tags = kept
	return map[string]any{}, nil
}

func (s *Server) pcrmListTags(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	tags, err := st.tagsLocked(cborStr(req.in, "resourceArn"))
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(*tags))
	for k := range *tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]any{}
	if len(keys) > 0 { // the model's tag list has at least one entry
		list := make([]any, 0, len(keys))
		for _, k := range keys {
			list = append(list, map[string]any{"Key": k, "Value": (*tags)[k]})
		}
		out["tags"] = list
	}
	return out, nil
}
