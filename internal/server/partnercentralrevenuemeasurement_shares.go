package server

import (
	"strconv"
	"strings"
	"time"
)

// Marketplace revenue shares: revisioned lists of Discovery catalog products
// with the deployment/organization accounts they cover, and the allocations
// (a share percentage over an effective period) made against them. An
// allocation names the share revision it is based on, which must be the
// latest.

type pcrmShareRevision struct {
	number   int64
	products []any // MarketplaceRevenueShareProductDetail
	modified time.Time
}

type pcrmShareAllocation struct {
	id, percent, from, until, status string
	revision                         int64
	created, modified                time.Time
}

type pcrmShare struct {
	id, arn, catalog string
	revisions        []pcrmShareRevision
	created          time.Time
	allocations      map[string]*pcrmShareAllocation
	tags             map[string]string
}

func (sh *pcrmShare) latest() pcrmShareRevision { return sh.revisions[len(sh.revisions)-1] }

func (sh *pcrmShare) revision(s string) (pcrmShareRevision, *cborErr) {
	if s == "" {
		return sh.latest(), nil
	}
	n, _ := pcrmParseRevision(s)
	for _, r := range sh.revisions {
		if r.number == n {
			return r, nil
		}
	}
	return pcrmShareRevision{}, pcrmNotFound("revision %s of revenue share %s was not found", s, sh.id)
}

// pcrmShareProducts resolves and checks a Products list.
func pcrmShareProducts(list []any) ([]any, *cborErr) {
	out := make([]any, 0, len(list))
	seen := map[string]bool{}
	for _, p := range list {
		pm, _ := p.(map[string]any)
		id := cborStr(pm, "ProductId")
		if seen[id] {
			return nil, pcrmInvalid("product " + id + " is listed more than once")
		}
		seen[id] = true
		l, err := pcrmProduct(id)
		if err != nil {
			return nil, err
		}
		accounts := make([]any, 0, 2)
		types := map[string]bool{}
		for _, a := range cborList(pm, "Accounts") {
			am, _ := a.(map[string]any)
			typ := cborStr(am, "AccountType")
			if types[typ] {
				return nil, pcrmInvalid("product " + id + " lists account type " + typ + " more than once")
			}
			types[typ] = true
			ids := cborStrings(am, "AccountIds")
			accounts = append(accounts, map[string]any{"AccountType": typ, "Count": len(ids), "AccountIds": cborAnyStrings(ids)})
		}
		out = append(out, map[string]any{"ProductId": id, "ProductCode": mpentProductCode(id), "ProductName": l.name, "Accounts": accounts})
	}
	return out, nil
}

// productSummaries drops the account IDs (summaries carry counts).
func pcrmProductSummaries(products []any) []any {
	out := pcbenCopyJSON(products).([]any)
	for _, p := range out {
		pm, _ := p.(map[string]any)
		for _, a := range cborList(pm, "Accounts") {
			if am, ok := a.(map[string]any); ok {
				delete(am, "AccountIds")
			}
		}
	}
	return out
}

func (sh *pcrmShare) counts(out map[string]any) {
	var periods [][2]string
	active := 0
	for _, al := range sh.allocations {
		if al.status == "ACTIVE" {
			active++
			periods = append(periods, [2]string{al.from, al.until})
		}
	}
	pcrmEffective(out, periods)
	out["TotalActiveMarketplaceRevenueShareAllocationCount"], out["TotalMarketplaceRevenueShareAllocationCount"] = active, len(sh.allocations)
}

func (sh *pcrmShare) payload(rev pcrmShareRevision) map[string]any {
	out := map[string]any{"Id": sh.id, "Arn": sh.arn, "Catalog": sh.catalog, "Products": pcbenCopyJSON(rev.products),
		"CreatedDate": cborEpoch(sh.created), "LastModifiedDate": cborEpoch(rev.modified),
		"Revision": strconv.FormatInt(rev.number, 10), "LatestRevision": strconv.FormatInt(sh.latest().number, 10)}
	sh.counts(out)
	return out
}

func (st *pcrmStore) shareLocked(catalog, identifier string) (*pcrmShare, *cborErr) {
	sh := st.shares[pcbenIdentifier(identifier)]
	if sh == nil || sh.catalog != catalog || (strings.HasPrefix(identifier, "arn:") && identifier != sh.arn) {
		return nil, pcrmNotFound("revenue share %s was not found", identifier)
	}
	return sh, nil
}

func (s *Server) pcrmCreateShare(req cborRequest) (map[string]any, *cborErr) {
	tags, err := pcrmTagsIn(cborList(req.in, "Tags"))
	if err != nil {
		return nil, err
	}
	products, err := pcrmShareProducts(cborList(req.in, "Products"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	token := cborStr(req.in, "ClientToken")
	sh := (*pcrmShare)(nil)
	if id, hit, mismatch := st.tokens.lookup("CreateMarketplaceRevenueShare", token, req.in); mismatch {
		return nil, pcrmTokenConflict()
	} else if hit {
		sh = st.shares[id]
	}
	if sh == nil {
		if len(st.shares) >= pcrmMaxResources {
			return nil, pcrmQuota("at most %d revenue shares are allowed", pcrmMaxResources)
		}
		catalog := pcrmCatalog(req.in)
		id := "mrs-" + cborRandomID(13)
		sh = &pcrmShare{id: id, arn: pcrmArn(catalog, "marketplace-revenue-share/"+id), catalog: catalog, created: now, tags: tags,
			allocations: map[string]*pcrmShareAllocation{}, revisions: []pcrmShareRevision{{number: 1, products: products, modified: now}}}
		st.shares[id] = sh
		st.tokens.remember("CreateMarketplaceRevenueShare", token, req.in, id)
	}
	first := sh.revisions[0]
	return map[string]any{"Id": sh.id, "Arn": sh.arn, "Catalog": sh.catalog, "Products": pcrmProductSummaries(first.products),
		"CreatedDate": cborEpoch(sh.created), "LastModifiedDate": cborEpoch(first.modified), "Revision": strconv.FormatInt(first.number, 10)}, nil
}

func (s *Server) pcrmGetShare(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	sh, err := st.shareLocked(pcrmCatalog(req.in), cborStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	rev, err := sh.revision(cborStr(req.in, "Revision"))
	if err != nil {
		return nil, err
	}
	return sh.payload(rev), nil
}

func (s *Server) pcrmUpdateShare(req cborRequest) (map[string]any, *cborErr) {
	products, err := pcrmShareProducts(cborList(req.in, "Products"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	sh, err := st.shareLocked(pcrmCatalog(req.in), cborStr(req.in, "Identifier"))
	if err != nil {
		return nil, err
	}
	token := cborStr(req.in, "ClientToken")
	if _, hit, mismatch := st.tokens.lookup("UpdateMarketplaceRevenueShare", token, req.in); mismatch {
		return nil, pcrmTokenConflict()
	} else if !hit {
		if n, _ := pcrmParseRevision(cborStr(req.in, "Revision")); n != sh.latest().number {
			return nil, pcrmConflict("REVISION_MISMATCH", "revision %s is not the latest revision (%d)", cborStr(req.in, "Revision"), sh.latest().number)
		}
		sh.revisions = append(sh.revisions, pcrmShareRevision{number: sh.latest().number + 1, products: products, modified: now})
		if len(sh.revisions) > pcrmMaxRevisions {
			sh.revisions = sh.revisions[len(sh.revisions)-pcrmMaxRevisions:]
		}
		st.tokens.remember("UpdateMarketplaceRevenueShare", token, req.in, sh.id)
	}
	latest := sh.latest()
	return map[string]any{"Id": sh.id, "Arn": sh.arn, "Products": pcrmProductSummaries(latest.products),
		"LastModifiedDate": cborEpoch(latest.modified), "LatestRevision": strconv.FormatInt(latest.number, 10)}, nil
}

func (s *Server) pcrmListShares(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	ids := map[string]bool{}
	for _, id := range cborStrings(req.in, "Identifiers") {
		ids[pcbenIdentifier(id)] = true
	}
	productIDs, codes := cborStrings(req.in, "ProductIds"), cborStrings(req.in, "ProductCodes")
	var list []*pcrmShare
	for _, sh := range st.shares {
		if sh.catalog != pcrmCatalog(req.in) || (len(ids) > 0 && !ids[sh.id]) || !pcrmCreatedIn(req.in, sh.created) {
			continue
		}
		if len(productIDs) > 0 || len(codes) > 0 {
			hit := false
			for _, p := range sh.latest().products {
				pm, _ := p.(map[string]any)
				hit = hit || pcbenContains(productIDs, cborStr(pm, "ProductId")) || pcbenContains(codes, cborStr(pm, "ProductCode"))
			}
			if !hit {
				continue
			}
		}
		list = append(list, sh)
	}
	pcrmSortByModified(list, func(sh *pcrmShare) time.Time { return sh.latest().modified },
		func(sh *pcrmShare) string { return sh.id }, cborStr(req.in, "SortOrder") == "DESCENDING")
	start, end, next, err := pcrmPage(req.in, len(list), pcrmDefaultPage)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, sh := range list[start:end] {
		latest := sh.latest()
		item := map[string]any{"Id": sh.id, "Arn": sh.arn, "Catalog": sh.catalog, "Products": pcrmProductSummaries(latest.products),
			"CreatedDate": cborEpoch(sh.created), "LastModifiedDate": cborEpoch(latest.modified), "LatestRevision": strconv.FormatInt(latest.number, 10)}
		sh.counts(item)
		items = append(items, item)
	}
	return map[string]any{"MarketplaceRevenueShareSummaries": items, "NextToken": next}, nil
}

// ---- share allocations ----

func (al *pcrmShareAllocation) payload(sh *pcrmShare, full bool) map[string]any {
	out := map[string]any{"MarketplaceRevenueShareAllocationId": al.id, "MarketplaceRevenueShareIdentifier": sh.id,
		"EffectiveFrom": al.from, "EffectiveUntil": al.until, "RevenueSharePercent": al.percent, "Status": al.status,
		"CreatedDate": cborEpoch(al.created), "LastModifiedDate": cborEpoch(al.modified)}
	if full {
		out["MarketplaceRevenueShareRevision"] = strconv.FormatInt(al.revision, 10)
		out["MarketplaceRevenueShareLatestRevision"] = strconv.FormatInt(sh.latest().number, 10)
	}
	return out
}

// shareAtLatest resolves the share and checks the revision the call is
// based on is its latest.
func (st *pcrmStore) shareAtLatestLocked(in map[string]any) (*pcrmShare, *cborErr) {
	sh, err := st.shareLocked(pcrmCatalog(in), cborStr(in, "MarketplaceRevenueShareIdentifier"))
	if err != nil {
		return nil, err
	}
	if n, _ := pcrmParseRevision(cborStr(in, "MarketplaceRevenueShareRevision")); n != sh.latest().number {
		return nil, pcrmConflict("REVISION_MISMATCH", "revision %s is not the latest revision (%d)", cborStr(in, "MarketplaceRevenueShareRevision"), sh.latest().number)
	}
	return sh, nil
}

func (s *Server) pcrmCreateShareAllocation(req cborRequest) (map[string]any, *cborErr) {
	from, until, percent := cborStr(req.in, "EffectiveFrom"), cborStr(req.in, "EffectiveUntil"), cborStr(req.in, "RevenueSharePercent")
	if err := pcrmPeriod(from, until); err != nil {
		return nil, pcrmBusiness("%s", err.Error())
	}
	if err := pcrmPercent(percent); err != nil {
		return nil, pcrmBusiness("%s", err.Error())
	}
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	token := cborStr(req.in, "ClientToken")
	id, hit, mismatch := st.tokens.lookup("CreateMarketplaceRevenueShareAllocation", token, req.in)
	if mismatch {
		return nil, pcrmTokenConflict()
	}
	if hit {
		sh, err := st.shareLocked(pcrmCatalog(req.in), cborStr(req.in, "MarketplaceRevenueShareIdentifier"))
		if err == nil && sh.allocations[id] != nil {
			return sh.allocations[id].payload(sh, true), nil
		}
	}
	sh, err := st.shareAtLatestLocked(req.in)
	if err != nil {
		return nil, err
	}
	if len(sh.allocations) >= pcrmMaxAllocations {
		return nil, pcrmQuota("a revenue share can have at most %d allocations", pcrmMaxAllocations)
	}
	for _, other := range sh.allocations {
		if other.status == "ACTIVE" && from < other.until && other.from < until {
			return nil, pcrmConflict("RESOURCE_ALREADY_EXISTS", "active allocation %s already covers part of that period", other.id)
		}
	}
	al := &pcrmShareAllocation{id: "mrsa-" + cborRandomID(13), percent: percent, from: from, until: until, status: "ACTIVE",
		revision: sh.latest().number, created: now, modified: now}
	sh.allocations[al.id] = al
	st.tokens.remember("CreateMarketplaceRevenueShareAllocation", token, req.in, al.id)
	return al.payload(sh, true), nil
}

func (s *Server) pcrmUpdateShareAllocation(req cborRequest) (map[string]any, *cborErr) {
	if p := cborStr(req.in, "RevenueSharePercent"); p != "" {
		if err := pcrmPercent(p); err != nil {
			return nil, pcrmBusiness("%s", err.Error())
		}
	}
	now := time.Now().UTC()
	st := s.partnerCentralRevenueMeasurement
	st.lock(now)
	defer st.mu.Unlock()
	if _, hit, mismatch := st.tokens.lookup("UpdateMarketplaceRevenueShareAllocation", cborStr(req.in, "ClientToken"), req.in); mismatch {
		return nil, pcrmTokenConflict()
	} else if hit {
		sh, err := st.shareLocked(pcrmCatalog(req.in), cborStr(req.in, "MarketplaceRevenueShareIdentifier"))
		if err == nil && sh.allocations[cborStr(req.in, "MarketplaceRevenueShareAllocationId")] != nil {
			return sh.allocations[cborStr(req.in, "MarketplaceRevenueShareAllocationId")].payload(sh, true), nil
		}
	}
	sh, err := st.shareAtLatestLocked(req.in)
	if err != nil {
		return nil, err
	}
	al := sh.allocations[cborStr(req.in, "MarketplaceRevenueShareAllocationId")]
	if al == nil {
		return nil, pcrmNotFound("allocation %s was not found", cborStr(req.in, "MarketplaceRevenueShareAllocationId"))
	}
	status := cborStr(req.in, "Status")
	if status == "ACTIVE" && al.status != "ACTIVE" {
		for _, other := range sh.allocations {
			if other != al && other.status == "ACTIVE" && al.from < other.until && other.from < al.until {
				return nil, pcrmConflict("RESOURCE_ALREADY_EXISTS", "active allocation %s already covers part of that period", other.id)
			}
		}
	}
	if p := cborStr(req.in, "RevenueSharePercent"); p != "" {
		al.percent = p
	}
	if status != "" {
		al.status = status
	}
	al.revision, al.modified = sh.latest().number, now
	st.tokens.remember("UpdateMarketplaceRevenueShareAllocation", cborStr(req.in, "ClientToken"), req.in, al.id)
	return al.payload(sh, true), nil
}

func (s *Server) pcrmGetShareAllocation(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	sh, err := st.shareLocked(pcrmCatalog(req.in), cborStr(req.in, "MarketplaceRevenueShareIdentifier"))
	if err != nil {
		return nil, err
	}
	al := sh.allocations[cborStr(req.in, "MarketplaceRevenueShareAllocationId")]
	if al == nil {
		return nil, pcrmNotFound("allocation %s was not found", cborStr(req.in, "MarketplaceRevenueShareAllocationId"))
	}
	if r := cborStr(req.in, "MarketplaceRevenueShareRevision"); r != "" {
		if n, _ := pcrmParseRevision(r); n < al.revision || n > sh.latest().number {
			return nil, pcrmNotFound("allocation %s has no revision %s", al.id, r)
		}
	}
	return al.payload(sh, true), nil
}

func (s *Server) pcrmListShareAllocations(req cborRequest) (map[string]any, *cborErr) {
	st := s.partnerCentralRevenueMeasurement
	st.lock(time.Now().UTC())
	defer st.mu.Unlock()
	sh, err := st.shareLocked(pcrmCatalog(req.in), cborStr(req.in, "MarketplaceRevenueShareIdentifier"))
	if err != nil {
		return nil, err
	}
	if r := cborStr(req.in, "MarketplaceRevenueShareRevision"); r != "" {
		if _, err := sh.revision(r); err != nil {
			return nil, err
		}
	}
	var list []*pcrmShareAllocation
	for _, al := range sh.allocations {
		if (cborStr(req.in, "StatusFilter") != "" && al.status != cborStr(req.in, "StatusFilter")) || !pcrmPeriodFilters(req.in, al.from, al.until) {
			continue
		}
		list = append(list, al)
	}
	pcrmSortByFrom(list, func(al *pcrmShareAllocation) string { return al.from }, func(al *pcrmShareAllocation) string { return al.id },
		cborStr(req.in, "SortOrder") == "DESCENDING")
	start, end, next, err := pcrmPage(req.in, len(list), pcrmDefaultPage)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, al := range list[start:end] {
		items = append(items, al.payload(sh, false))
	}
	return map[string]any{"MarketplaceRevenueShareAllocationSummaries": items, "NextToken": next}, nil
}
