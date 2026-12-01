package server

import (
	"net"
	"strings"
	"time"
)

// Access sources (CIDRs or core network segments allowed to query a DNS
// view) and access tokens (DoH/DoT bearer tokens for a DNS view).

const r53grMaxTokenLife = 2 * 365 * 24 * time.Hour

// r53grSourceAddress checks cidr against ipAddressType and returns the type.
func r53grSourceAddress(cidr, ipType string) (string, *lcoreErr) {
	if cidr == "" {
		if ipType != "" && ipType != "NONE" {
			return "", r53grValidation("ipAddressType %s needs a cidr", ipType)
		}
		return "NONE", nil
	}
	ip := net.ParseIP(cidr)
	if ip == nil {
		var err error
		if ip, _, err = net.ParseCIDR(cidr); err != nil {
			return "", r53grValidation("cidr %q is not an IP address or CIDR range", cidr)
		}
	}
	family := "IPV6"
	if ip.To4() != nil {
		family = "IPV4"
	}
	if ipType != "" && ipType != family {
		return "", r53grValidation("cidr %s is not an %s range", cidr, ipType)
	}
	return family, nil
}

// r53grEndpointSegments returns the core network segments an access source
// on endpoint id may name (nil: any). It reads this store, releases it, then
// asks Network Manager, so the two locks are never held together.
func (s *Server) r53grEndpointSegments(id string) ([]string, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	ep, e := st.liveLocked(r53grKindEndpoint, id)
	coreArn := ""
	if e == nil {
		coreArn = lcoreStr(ep.out, "coreNetworkArn")
	}
	st.mu.Unlock()
	if e != nil {
		return nil, e
	}
	segments, ok := s.r53grCoreNetwork(coreArn)
	if !ok {
		return nil, r53grConflict(r53grKindEndpoint, id, "core network %s of endpoint %s no longer exists", coreArn, id)
	}
	return segments, nil
}

func (s *Server) r53grCreateAccessSource(in map[string]any) (map[string]any, *lcoreErr) {
	tags, e := r53grTags(nil, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	cidr, endpoint, segment := lcoreStr(in, "cidr"), lcoreStr(in, "coreNetworkEndpointId"), lcoreStr(in, "segment")
	if (cidr == "") == (endpoint == "") {
		return nil, r53grValidation("an access source takes either a cidr or a coreNetworkEndpointId")
	}
	if segment != "" && endpoint == "" {
		return nil, r53grValidation("segment goes with coreNetworkEndpointId")
	}
	ipType, e := r53grSourceAddress(cidr, lcoreStr(in, "ipAddressType"))
	if e != nil {
		return nil, e
	}
	if endpoint != "" {
		segments, e := s.r53grEndpointSegments(endpoint)
		if e != nil {
			return nil, e
		}
		if segment != "" && segments != nil && !containsString(segments, segment) {
			return nil, r53grValidation("segment %s is not in the core network's live policy", segment)
		}
	}
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if rec := st.byTokenLocked(r53grKindAccessSource, lcoreStr(in, "clientToken")); rec != nil {
		return rec.render(), nil
	}
	view, e := st.liveLocked(r53grKindView, lcoreStr(in, "dnsViewId"))
	if e != nil {
		return nil, e
	}
	if endpoint != "" {
		// Re-checked under the lock: the endpoint may have gone meanwhile.
		ep, e := st.liveLocked(r53grKindEndpoint, endpoint)
		if e != nil {
			return nil, e
		}
		if ep.parent != view.parent {
			return nil, r53grValidation("core network endpoint %s belongs to another global resolver", endpoint)
		}
	}
	out := r53grPick(in, "cidr", "name", "coreNetworkEndpointId", "segment", "protocol")
	out["dnsViewId"], out["ipAddressType"] = view.id, ipType
	rec, e := st.newRecLocked(r53grKindAccessSource, view.id, lcoreStr(in, "clientToken"), out, tags, now)
	if e != nil {
		return nil, e
	}
	return rec.render(), nil
}

func (s *Server) r53grGetAccessSource(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grGet(r53grKindAccessSource, lcoreStr(in, "accessSourceId"))
}

func (s *Server) r53grUpdateAccessSource(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindAccessSource, lcoreStr(in, "accessSourceId"))
	if e != nil {
		return nil, e
	}
	changes := r53grPick(in, "name", "protocol", "cidr")
	if _, ok := changes["cidr"]; ok && rec.out["coreNetworkEndpointId"] != nil {
		return nil, r53grValidation("an access source on a core network endpoint has no cidr")
	}
	next := rec.update(changes)
	if rec.out["coreNetworkEndpointId"] == nil {
		ipType, e := r53grSourceAddress(lcoreStr(next, "cidr"), lcoreStr(in, "ipAddressType"))
		if e != nil {
			return nil, e
		}
		next["ipAddressType"] = ipType
	} else if t := lcoreStr(in, "ipAddressType"); t != "" && t != "NONE" {
		return nil, r53grValidation("an access source on a core network endpoint has ipAddressType NONE")
	}
	parent := rec.parent
	if id := lcoreStr(in, "dnsViewId"); id != "" && id != rec.parent {
		view, e := st.liveLocked(r53grKindView, id)
		if e != nil {
			return nil, e
		}
		old := st.recs[rec.parent]
		if old != nil && old.parent != view.parent && rec.out["coreNetworkEndpointId"] != nil {
			return nil, r53grValidation("DNS view %s belongs to another global resolver than the access source's endpoint", id)
		}
		parent = view.id
		next["dnsViewId"] = view.id
	}
	rec.out, rec.parent = next, parent
	rec.updated = now
	rec.transit("UPDATING", "OPERATIONAL", now.Add(st.delay))
	return rec.render(), nil
}

func (s *Server) r53grDeleteAccessSource(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grDelete(r53grKindAccessSource, lcoreStr(in, "accessSourceId"), nil)
}

func (s *Server) r53grListAccessSources(in map[string]any) (map[string]any, *lcoreErr) {
	return s.r53grList(in, r53grKindAccessSource, "", "accessSources", "AccessSourcesItem")
}

// ---- access tokens ----

// r53grTime reads a timestamp member sent as ISO 8601 text or epoch seconds.
func r53grTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case float64:
		if t < 0 || t > 1e11 {
			return time.Time{}, false
		}
		return time.Unix(int64(t), 0).UTC(), true
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02"} {
			if parsed, err := time.Parse(layout, strings.TrimSpace(t)); err == nil {
				return parsed.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

// tokenOut renders a token without its secret value.
func (st *r53grStore) tokenOutLocked(rec *r53grRec) map[string]any {
	out := rec.render()
	if view := st.recs[rec.parent]; view != nil {
		out["globalResolverId"] = view.parent
	}
	return out
}

func (s *Server) r53grCreateAccessToken(in map[string]any) (map[string]any, *lcoreErr) {
	tags, e := r53grTags(nil, lcoreObj(in, "tags"))
	if e != nil {
		return nil, e
	}
	now := time.Now().UTC()
	expires := now.Add(365 * 24 * time.Hour)
	if v, ok := in["expiresAt"]; ok {
		t, ok := r53grTime(v)
		if !ok {
			return nil, r53grValidation("expiresAt must be an ISO 8601 timestamp")
		}
		if !t.After(now) || t.Sub(now) > r53grMaxTokenLife {
			return nil, r53grValidation("expiresAt must be in the future and at most two years away")
		}
		expires = t
	}
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	token := lcoreStr(in, "clientToken")
	if rec := st.byTokenLocked(r53grKindAccessToken, token); rec != nil {
		// A retried create never re-sends the secret.
		return nil, r53grConflict(r53grKindAccessToken, rec.id, "an access token was already created with clientToken %s", token)
	}
	view, e := st.liveLocked(r53grKindView, lcoreStr(in, "dnsViewId"))
	if e != nil {
		return nil, e
	}
	value := randomHex(32)
	if value == "" {
		return nil, &lcoreErr{status: 500, code: "InternalServerException", msg: "could not generate an access token"}
	}
	out := r53grPick(in, "name")
	out["dnsViewId"], out["expiresAt"] = view.id, lcoreISO(expires)
	rec, e := st.newRecLocked(r53grKindAccessToken, view.id, token, out, tags, now)
	if e != nil {
		return nil, e
	}
	rec.value = "r53gr-" + value
	created := st.tokenOutLocked(rec)
	created["value"] = rec.value
	return created, nil
}

func (s *Server) r53grGetAccessToken(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	rec, e := st.getLocked(r53grKindAccessToken, lcoreStr(in, "accessTokenId"))
	if e != nil {
		return nil, e
	}
	out := st.tokenOutLocked(rec)
	// The model requires value; the secret itself is shown only at creation.
	out["value"] = ""
	return out, nil
}

func (s *Server) r53grUpdateAccessToken(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.r53gr
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	rec, e := st.liveLocked(r53grKindAccessToken, lcoreStr(in, "accessTokenId"))
	if e != nil {
		return nil, e
	}
	rec.out = rec.update(r53grPick(in, "name"))
	rec.updated = now
	return map[string]any{"id": rec.id, "name": rec.out["name"]}, nil
}

func (s *Server) r53grDeleteAccessToken(in map[string]any) (map[string]any, *lcoreErr) {
	out, e := s.r53grDelete(r53grKindAccessToken, lcoreStr(in, "accessTokenId"), nil)
	if e != nil {
		return nil, e
	}
	return map[string]any{"id": out["id"], "status": out["status"], "deletedAt": out["updatedAt"]}, nil
}

func (s *Server) r53grListAccessTokens(in map[string]any) (map[string]any, *lcoreErr) {
	view := lcoreStr(in, "dnsViewId")
	st := s.r53gr
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	if _, e := st.getLocked(r53grKindView, view); e != nil {
		return nil, e
	}
	recs := st.childrenLocked(r53grKindAccessToken, view)
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		items = append(items, st.tokenOutLocked(rec))
	}
	filtered, e := r53grFilter(in, items, "AccessTokenItem")
	if e != nil {
		return nil, e
	}
	return r53grPage(in, filtered, "accessTokens")
}
