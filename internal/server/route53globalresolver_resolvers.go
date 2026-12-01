package server

import (
	"crypto/sha256"
	"fmt"
	"net"
	"strings"
	"time"
)

// Global resolvers, DNS views and hosted zone associations.

func r53grAnyStrings(items []string) []any {
	out := make([]any, len(items))
	for i, v := range items {
		out[i] = v
	}
	return out
}

// r53grRegions checks a region list: non-empty, distinct, at most 20.
func r53grRegions(list []any) ([]any, *lcoreErr) {
	regions := lcoreStrings(list)
	if len(regions) == 0 || len(regions) > 20 {
		return nil, r53grValidation("regions must list 1 to 20 Regions")
	}
	seen := map[string]bool{}
	for _, r := range regions {
		if r == "" || seen[r] {
			return nil, r53grValidation("regions must be distinct, non-empty Region names")
		}
		seen[r] = true
	}
	return r53grAnyStrings(regions), nil
}

// r53grAddresses derives a resolver's anycast addresses from its ID.
func r53grAddresses(id, ipType string) map[string]any {
	h := sha256.Sum256([]byte(id))
	out := map[string]any{
		"ipv4Addresses": []any{fmt.Sprintf("198.18.%d.%d", h[0], h[1]|1), fmt.Sprintf("198.19.%d.%d", h[2], h[3]|1)},
		"ipv6Addresses": nil,
	}
	if ipType == "DUAL_STACK" {
		out["ipv6Addresses"] = []any{fmt.Sprintf("2600:9000:5300:%x::1", int(h[4])<<8|int(h[5])), fmt.Sprintf("2600:9000:5301:%x::1", int(h[6])<<8|int(h[7]))}
	}
	return out
}

func (s *Server) r53grCreateResolver(in map[string]any) (map[string]any, *lcoreErr) {
	regions, e := r53grRegions(lcoreList(in, "regions"))
	if e != nil {
		return nil, e
	}
	tags, e := r53grTags(nil, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	token := lcoreStr(in, "clientToken")
	if rec := st.byTokenLocked(r53grKindResolver, token); rec != nil {
		return rec.render(), nil
	}
	name := lcoreStr(in, "name")
	if st.nameTakenLocked(r53grKindResolver, "", name, "") {
		return nil, r53grConflict(r53grKindResolver, name, "a global resolver named %s already exists", name)
	}
	if token == "" {
		token = lwebUUID()
	}
	out := r53grPick(in, "name", "description", "observabilityRegion")
	out["regions"] = regions
	out["ipAddressType"] = r53grDefault(lcoreStr(in, "ipAddressType"), "IPV4")
	out["publicIpStatus"] = r53grDefault(lcoreStr(in, "publicIpStatus"), "ENABLED_RESERVED")
	rec, e := st.newRecLocked(r53grKindResolver, "", token, out, tags, now)
	if e != nil {
		return nil, e
	}
	rec.out = rec.update(r53grAddresses(rec.id, lcoreStr(out, "ipAddressType")))
	rec.out["dnsName"] = rec.id + ".globalresolver.route53.on.aws"
	return rec.render(), nil
}

func r53grDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (s *Server) r53grGetResolver(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindResolver, lcoreStr(in, "globalResolverId"))
}

// r53grGet renders one record of kind.
func (s *Server) r53grGet(kind, id string) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rec, e := st.getLocked(kind, id)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (s *Server) r53grUpdateResolver(in map[string]any) (map[string]any, *lcoreErr) {
	changes := r53grPick(in, "name", "description", "observabilityRegion", "publicIpStatus")
	if list, ok := in["regions"].([]any); ok {
		regions, e := r53grRegions(list)
		if e != nil {
			return nil, e
		}
		changes["regions"] = regions
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindResolver, lcoreStr(in, "globalResolverId"))
	if e != nil {
		return nil, e
	}
	if name, ok := changes["name"].(string); ok && st.nameTakenLocked(r53grKindResolver, "", name, rec.id) {
		return nil, r53grConflict(r53grKindResolver, rec.id, "a global resolver named %s already exists", name)
	}
	if t := lcoreStr(in, "ipAddressType"); t != "" {
		for k, v := range r53grAddresses(rec.id, t) {
			changes[k] = v
		}
		changes["ipAddressType"] = t
	}
	if regions, ok := changes["regions"].([]any); ok {
		// Core network endpoints may only scope addresses to the resolver's Regions.
		for _, ep := range st.childrenLocked(r53grKindEndpoint, rec.id) {
			if bad := r53grOutsideRegions(ep, lcoreStrings(regions)); bad != "" {
				return nil, r53grConflict(r53grKindResolver, rec.id, "core network endpoint %s uses Region %s", ep.id, bad)
			}
		}
	}
	rec.out = rec.update(changes)
	rec.updated = now
	rec.transit("UPDATING", "OPERATIONAL", now.Add(st.delay))
	return rec.render(), nil
}

func (s *Server) r53grDeleteResolver(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grDelete(r53grKindResolver, lcoreStr(in, "globalResolverId"), nil)
}

// r53grDelete starts deleting a record; check may refuse it under the lock.
// The record and what belongs to it are removed when the delete settles.
func (s *Server) r53grDelete(kind, id string, check func(st *r53grStore, rec *r53grRec) *lcoreErr) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.getLocked(kind, id)
	if e != nil {
		return nil, e
	}
	if rec.status != "DELETING" {
		if check != nil {
			if e := check(st, rec); e != nil {
				return nil, e
			}
		}
		rec.updated = now
		rec.transit("DELETING", "", now.Add(st.delay))
	}
	return rec.render(), nil
}

func (s *Server) r53grListResolvers(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grList(in, r53grKindResolver, "", "globalResolvers", "")
}

// r53grList renders the records of kind under parent, filtered and paged.
func (s *Server) r53grList(in map[string]any, kind, parent, key, itemShape string) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	recs := st.childrenLocked(kind, parent)
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		items = append(items, rec.render())
	}
	filtered, e := r53grFilter(in, items, itemShape)
	if e != nil {
		return nil, e
	}
	return r53grPage(in, filtered, key)
}

// ---- DNS views ----

func (s *Server) r53grCreateView(in map[string]any) (map[string]any, *lcoreErr) {
	tags, e := r53grTags(nil, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if rec := st.byTokenLocked(r53grKindView, lcoreStr(in, "clientToken")); rec != nil {
		return rec.render(), nil
	}
	gr, e := st.liveLocked(r53grKindResolver, lcoreStr(in, "globalResolverId"))
	if e != nil {
		return nil, e
	}
	name := lcoreStr(in, "name")
	if st.nameTakenLocked(r53grKindView, gr.id, name, "") {
		return nil, r53grConflict(r53grKindView, name, "global resolver %s already has a DNS view named %s", gr.id, name)
	}
	out := r53grPick(in, "name", "description")
	out["globalResolverId"] = gr.id
	out["dnssecValidation"] = r53grDefault(lcoreStr(in, "dnssecValidation"), "ENABLED")
	out["ednsClientSubnet"] = r53grDefault(lcoreStr(in, "ednsClientSubnet"), "ENABLED")
	out["firewallRulesFailOpen"] = r53grDefault(lcoreStr(in, "firewallRulesFailOpen"), "DISABLED")
	token := lcoreStr(in, "clientToken")
	if token == "" {
		token = lwebUUID() // DNS view summaries always carry a clientToken
	}
	rec, e := st.newRecLocked(r53grKindView, gr.id, token, out, tags, now)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (s *Server) r53grGetView(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindView, lcoreStr(in, "dnsViewId"))
}

func (s *Server) r53grUpdateView(in map[string]any) (map[string]any, *lcoreErr) {
	changes := r53grPick(in, "name", "description", "dnssecValidation", "ednsClientSubnet", "firewallRulesFailOpen")
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindView, lcoreStr(in, "dnsViewId"))
	if e != nil {
		return nil, e
	}
	if name, ok := changes["name"].(string); ok && st.nameTakenLocked(r53grKindView, rec.parent, name, rec.id) {
		return nil, r53grConflict(r53grKindView, rec.id, "global resolver %s already has a DNS view named %s", rec.parent, name)
	}
	rec.out = rec.update(changes)
	rec.updated = now
	// A disabled view stays disabled; its settings still change.
	if rec.status != "DISABLED" && rec.status != "DISABLING" {
		rec.transit("UPDATING", "OPERATIONAL", now.Add(st.delay))
	}
	return rec.render(), nil
}

// r53grToggleView moves a view to enabled or disabled through a transition.
func (s *Server) r53grToggleView(in map[string]any, enable bool) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindView, lcoreStr(in, "dnsViewId"))
	if e != nil {
		return nil, e
	}
	disabled := rec.status == "DISABLED" || rec.status == "DISABLING"
	switch {
	case enable && !disabled:
		return nil, r53grConflict(r53grKindView, rec.id, "DNS view %s is not disabled (status %s)", rec.id, rec.status)
	case !enable && disabled:
		return nil, r53grConflict(r53grKindView, rec.id, "DNS view %s is already disabled", rec.id)
	case enable:
		rec.transit("ENABLING", "OPERATIONAL", now.Add(st.delay))
	default:
		rec.transit("DISABLING", "DISABLED", now.Add(st.delay))
	}
	rec.updated = now
	return rec.render(), nil
}

func (s *Server) r53grEnableView(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grToggleView(in, true)
}

func (s *Server) r53grDisableView(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grToggleView(in, false)
}

func (s *Server) r53grDeleteView(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grDelete(r53grKindView, lcoreStr(in, "dnsViewId"), nil)
}

func (s *Server) r53grListViews(in map[string]any) (map[string]any, *lcoreErr) {
	id := lcoreStr(in, "globalResolverId")
	if _, e := s.r53grGet(r53grKindResolver, id); e != nil {
		return nil, e
	}
	return s.r53grList(in, r53grKindView, id, "dnsViews", "")
}

// r53grListSharedViews lists DNS views other accounts share with this one
// through RAM. Stackyard runs a single account, so none are shared with it;
// the request is still validated and paged.
func (s *Server) r53grListSharedViews(in map[string]any) (map[string]any, *lcoreErr) {
	return r53grPage(in, []any{}, "dnsViews")
}

// ---- hosted zone associations ----

// r53grAssociable reports whether arn names a live DNS view or global resolver.
func (st *r53grStore) associableLocked(arn string) (*r53grRec, *lcoreErr) {
	rec := st.recs[st.arns[arn]]
	if rec == nil || (rec.kind != r53grKindView && rec.kind != r53grKindResolver) {
		return nil, &lcoreErr{status: 404, code: "ResourceNotFoundException", msg: fmt.Sprintf("no DNS view or global resolver has ARN %s", arn), resID: arn, resType: r53grKindView}
	}
	if rec.status == "DELETING" {
		return nil, r53grConflict(rec.kind, rec.id, "%s %s is being deleted", rec.kind, rec.id)
	}
	return rec, nil
}

func (s *Server) r53grAssociateHostedZone(in map[string]any) (map[string]any, *lcoreErr) {
	zone := strings.TrimPrefix(lcoreStr(in, "hostedZoneId"), "/hostedzone/")
	// Route 53's lock is taken and released before this store's.
	zoneName, ok := s.route53.HostedZoneName(zone)
	if !ok {
		return nil, &lcoreErr{status: 404, code: "ResourceNotFoundException", msg: fmt.Sprintf("hosted zone %s not found", zone), resID: zone, resType: "HostedZone"}
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	arn := lcoreStr(in, "resourceArn")
	if _, e := st.associableLocked(arn); e != nil {
		return nil, e
	}
	if hza := st.hzaLocked(zone, arn); hza != nil {
		return nil, r53grConflict(r53grKindHZA, hza.id, "hosted zone %s is already associated with %s", zone, arn)
	}
	out := map[string]any{"hostedZoneId": zone, "hostedZoneName": zoneName, "resourceArn": arn, "name": lcoreStr(in, "name")}
	rec, e := st.newRecLocked(r53grKindHZA, "", "", out, nil, now)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (st *r53grStore) hzaLocked(zone, arn string) *r53grRec {
	for _, rec := range st.recs {
		if rec.kind == r53grKindHZA && rec.out["hostedZoneId"] == zone && rec.out["resourceArn"] == arn {
			return rec
		}
	}
	return nil
}

func (s *Server) r53grDisassociateHostedZone(in map[string]any) (map[string]any, *lcoreErr) {
	zone := strings.TrimPrefix(lcoreStr(in, "hostedZoneId"), "/hostedzone/")
	arn := lcoreStr(in, "resourceArn")
	st := s.r53gr
	st.mu.Lock()
	rec := st.hzaLocked(zone, arn)
	st.mu.Unlock()
	if rec == nil {
		return nil, r53grNotFound(r53grKindHZA, zone+" "+arn)
	}
	return s.r53grDelete(r53grKindHZA, rec.id, nil)
}

func (s *Server) r53grGetHostedZoneAssociation(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindHZA, lcoreStr(in, "hostedZoneAssociationId"))
}

func (s *Server) r53grUpdateHostedZoneAssociation(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindHZA, lcoreStr(in, "hostedZoneAssociationId"))
	if e != nil {
		return nil, e
	}
	rec.out = rec.update(r53grPick(in, "name"))
	rec.updated = now
	return rec.render(), nil
}

func (s *Server) r53grListHostedZoneAssociations(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	arn := lcoreStr(in, "resourceArn")
	if arn != "" && st.arns[arn] == "" {
		return nil, &lcoreErr{status: 404, code: "ResourceNotFoundException", msg: fmt.Sprintf("resource %s not found", arn), resID: arn, resType: r53grKindView}
	}
	items := []any{}
	for _, rec := range st.childrenLocked(r53grKindHZA, "") {
		if arn == "" || rec.out["resourceArn"] == arn {
			items = append(items, rec.render())
		}
	}
	return r53grPage(in, items, "hostedZoneAssociations")
}

// ---- core network endpoints ----

// r53grCoreNetwork reports whether arn names a live Network Manager core
// network and returns the segments of its LIVE policy (nil without one).
// It takes the Network Manager lock, never this store's.
func (s *Server) r53grCoreNetwork(arn string) ([]string, bool) {
	nm := s.networkManager
	nm.mu.Lock()
	defer nm.mu.Unlock()
	rec := nm.byArn[arn]
	if rec == nil || rec.kind != "core-network" || rec.state == "DELETING" {
		return nil, false
	}
	var segments []string
	if p := nm.live(rec.id); p != nil && p.parsed != nil {
		for _, seg := range p.parsed.segments {
			segments = append(segments, seg.name)
		}
	}
	return segments, true
}

// r53grIPItem checks one endpoint address against the resolver's Regions.
func r53grIPItem(item map[string]any, regions []string) (map[string]any, *lcoreErr) {
	v4, v6 := lcoreStr(item, "ipv4Address"), lcoreStr(item, "ipv6Address")
	if v4 == "" && v6 == "" {
		return nil, r53grValidation("each IP address needs ipv4Address or ipv6Address")
	}
	if ip := net.ParseIP(v4); v4 != "" && (ip == nil || ip.To4() == nil) {
		return nil, r53grValidation("ipv4Address %q is not an IPv4 address", v4)
	}
	if ip := net.ParseIP(v6); v6 != "" && (ip == nil || ip.To4() != nil) {
		return nil, r53grValidation("ipv6Address %q is not an IPv6 address", v6)
	}
	scoped := lcoreStrings(lcoreList(item, "regions"))
	switch lcoreStr(item, "regionScope") {
	case "ALL":
		if len(scoped) > 0 {
			return nil, r53grValidation("regions may only be given with regionScope REGIONAL")
		}
	case "REGIONAL":
		if len(scoped) == 0 {
			return nil, r53grValidation("regionScope REGIONAL needs regions")
		}
	default:
		return nil, r53grValidation("regionScope must be ALL or REGIONAL")
	}
	for _, r := range scoped {
		if !containsString(regions, r) {
			return nil, r53grValidation("Region %s is not one of the global resolver's Regions", r)
		}
	}
	if lcoreStr(item, "dnsLabel") == "" {
		return nil, r53grValidation("each IP address needs a dnsLabel")
	}
	return r53grPick(item, "ipv4Address", "ipv6Address", "dnsLabel", "regionScope", "regions"), nil
}

const r53grMaxEndpointIPs = 20

// r53grEndpointIPs checks and stores a complete address list.
func r53grEndpointIPs(items []any, regions []string, dnsName string) ([]any, *lcoreErr) {
	if len(items) == 0 || len(items) > r53grMaxEndpointIPs {
		return nil, r53grValidation("ipAddresses must list 1 to %d addresses", r53grMaxEndpointIPs)
	}
	seen := map[string]bool{}
	out := make([]any, 0, len(items))
	for _, raw := range items {
		m, _ := raw.(map[string]any)
		item, e := r53grIPItem(m, regions)
		if e != nil {
			return nil, e
		}
		for _, k := range []string{"ipv4Address", "ipv6Address"} {
			if a := lcoreStr(item, k); a != "" {
				if seen[a] {
					return nil, r53grValidation("address %s is listed twice", a)
				}
				seen[a] = true
			}
		}
		item["dnsName"] = lcoreStr(item, "dnsLabel") + "." + dnsName
		out = append(out, item)
	}
	return out, nil
}

func r53grOutsideRegions(ep *r53grRec, regions []string) string {
	ips, _ := ep.out["ipAddresses"].([]any)
	for _, raw := range ips {
		m, _ := raw.(map[string]any)
		for _, r := range lcoreStrings(lcoreList(m, "regions")) {
			if !containsString(regions, r) {
				return r
			}
		}
	}
	return ""
}

func (s *Server) r53grCreateEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	tags, e := r53grTags(nil, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	coreArn := lcoreStr(in, "coreNetworkArn")
	// Network Manager's lock is taken and released before this store's.
	if _, ok := s.r53grCoreNetwork(coreArn); !ok {
		return nil, &lcoreErr{status: 404, code: "ResourceNotFoundException", msg: fmt.Sprintf("core network %s not found", coreArn), resID: coreArn, resType: "CoreNetwork"}
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if rec := st.byTokenLocked(r53grKindEndpoint, lcoreStr(in, "clientToken")); rec != nil {
		return rec.render(), nil
	}
	gr, e := st.liveLocked(r53grKindResolver, lcoreStr(in, "globalResolverId"))
	if e != nil {
		return nil, e
	}
	regions := lcoreStrings(lcoreList(gr.out, "regions"))
	ips, e := r53grEndpointIPs(lcoreList(in, "ipAddresses"), regions, lcoreStr(gr.out, "dnsName"))
	if e != nil {
		return nil, e
	}
	out := r53grPick(in, "name", "coreNetworkArn")
	out["globalResolverId"], out["ipAddresses"], out["availableRegions"] = gr.id, ips, r53grAnyStrings(regions)
	rec, e := st.newRecLocked(r53grKindEndpoint, gr.id, lcoreStr(in, "clientToken"), out, tags, now)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (s *Server) r53grGetEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindEndpoint, lcoreStr(in, "coreNetworkEndpointId"))
}

// r53grIPKey is the address an UpdateIpAddressEntry acts on.
func r53grIPKey(m map[string]any) string {
	if v := lcoreStr(m, "ipv4Address"); v != "" {
		return v
	}
	return lcoreStr(m, "ipv6Address")
}

// r53grApplyIPUpdates applies ADD/REMOVE/UPDATE entries to a copy of ips.
func r53grApplyIPUpdates(ips []any, updates []any, regions []string, dnsName string) ([]any, *lcoreErr) {
	if len(updates) > r53grMaxEndpointIPs {
		return nil, r53grValidation("updateIpAddresses takes at most %d entries", r53grMaxEndpointIPs)
	}
	next := append([]any(nil), ips...)
	find := func(key string) int {
		for i, raw := range next {
			if m, _ := raw.(map[string]any); key != "" && (m["ipv4Address"] == key || m["ipv6Address"] == key) {
				return i
			}
		}
		return -1
	}
	for _, raw := range updates {
		u, _ := raw.(map[string]any)
		key := r53grIPKey(u)
		i := find(key)
		switch lcoreStr(u, "operation") {
		case "ADD":
			if i >= 0 {
				return nil, r53grValidation("address %s is already on the endpoint", key)
			}
			next = append(next, r53grPick(u, "ipv4Address", "ipv6Address", "dnsLabel", "regionScope", "regions"))
		case "REMOVE":
			if i < 0 {
				return nil, r53grValidation("address %s is not on the endpoint", key)
			}
			next = append(next[:i:i], next[i+1:]...)
		case "UPDATE":
			if i < 0 {
				return nil, r53grValidation("address %s is not on the endpoint", key)
			}
			cur, _ := next[i].(map[string]any)
			merged := r53grPick(cur, "ipv4Address", "ipv6Address", "dnsLabel", "regionScope", "regions")
			for k, v := range r53grPick(u, "dnsLabel", "regionScope", "regions") {
				merged[k] = v
			}
			if merged["regionScope"] == "ALL" {
				delete(merged, "regions")
			}
			next = append(append(next[:i:i], merged), next[i+1:]...)
		}
	}
	return r53grEndpointIPs(next, regions, dnsName)
}

func (s *Server) r53grUpdateEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindEndpoint, lcoreStr(in, "coreNetworkEndpointId"))
	if e != nil {
		return nil, e
	}
	changes := r53grPick(in, "name")
	if updates := lcoreList(in, "updateIpAddresses"); len(updates) > 0 {
		gr := st.recs[rec.parent]
		if gr == nil {
			return nil, r53grNotFound(r53grKindResolver, rec.parent)
		}
		ips, _ := rec.out["ipAddresses"].([]any)
		next, e := r53grApplyIPUpdates(ips, updates, lcoreStrings(lcoreList(gr.out, "regions")), lcoreStr(gr.out, "dnsName"))
		if e != nil {
			return nil, e
		}
		changes["ipAddresses"] = next
	}
	rec.out = rec.update(changes)
	rec.updated = now
	rec.transit("UPDATING", "OPERATIONAL", now.Add(st.delay))
	return rec.render(), nil
}

func (s *Server) r53grDeleteEndpoint(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grDelete(r53grKindEndpoint, lcoreStr(in, "coreNetworkEndpointId"), func(st *r53grStore, rec *r53grRec) *lcoreErr {
		for _, src := range st.childrenLocked(r53grKindAccessSource, "") {
			if src.out["coreNetworkEndpointId"] == rec.id && src.status != "DELETING" {
				return r53grConflict(r53grKindEndpoint, rec.id, "access source %s uses core network endpoint %s", src.id, rec.id)
			}
		}
		return nil
	})
}

func (s *Server) r53grListEndpoints(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grList(in, r53grKindEndpoint, "", "coreNetworkEndpoints", "CoreNetworkEndpointsItem")
}
