package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Lambda Core network connectors: VPC egress attachments with immutable,
// numbered versions. A version is PENDING for the store delay, then ACTIVE
// (the previous active version turns INACTIVE). Deleting shows DELETING for
// the delay, then the connector is gone. Lambda Web revisions and MicroVMs
// reference connectors by ARN and are checked against this store.

const (
	lcoreMaxConnectors        = 50
	lcoreMaxConnectorVersions = 100
	lcoreMaxRuntimes          = 100
	lcoreMaxRuntimeChildren   = 100
	lcoreDefaultDelay         = time.Second
)

type lcoreConnVersion struct {
	version  int64
	config   any // conformed NetworkConnectorConfiguration; never mutated
	role     string
	state    string
	ready    time.Time
	modified time.Time
}

type lcoreConnector struct {
	name, id    string
	tags        map[string]string
	createToken string
	updateToken string
	versions    []*lcoreConnVersion // oldest first
	deleting    time.Time
}

type lcoreStore struct {
	mu         sync.Mutex
	delay      time.Duration
	connectors map[string]*lcoreConnector
	runtimes   map[string]*lcoreRuntime
}

func newLcoreStore() *lcoreStore {
	return &lcoreStore{delay: lcoreDefaultDelay, connectors: map[string]*lcoreConnector{}, runtimes: map[string]*lcoreRuntime{}}
}

func lcoreConnectorArn(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:network-connector:%s", lcoreRegion, lcoreAccount, name)
}

// settleLocked applies due state transitions.
func (st *lcoreStore) settleLocked(now time.Time) {
	for name, c := range st.connectors {
		if !c.deleting.IsZero() && now.Sub(c.deleting) >= st.delay {
			delete(st.connectors, name)
			continue
		}
		for i, v := range c.versions {
			if v.state != "PENDING" || now.Before(v.ready) {
				continue
			}
			v.state, v.modified = "ACTIVE", v.ready
			for _, older := range c.versions[:i] {
				if older.state == "ACTIVE" {
					older.state, older.modified = "INACTIVE", v.ready
				}
			}
		}
	}
	st.settleRuntimesLocked(now)
}

// active returns the newest ACTIVE version, or nil.
func (c *lcoreConnector) active() *lcoreConnVersion {
	for i := len(c.versions) - 1; i >= 0; i-- {
		if c.versions[i].state == "ACTIVE" {
			return c.versions[i]
		}
	}
	return nil
}

func (c *lcoreConnector) latest() *lcoreConnVersion { return c.versions[len(c.versions)-1] }

func (c *lcoreConnector) state() string {
	switch {
	case !c.deleting.IsZero():
		return "DELETING"
	case c.active() != nil:
		return "ACTIVE"
	}
	return c.latest().state
}

// findLocked resolves a name, ID or (optionally versioned) ARN. It returns
// the connector and the version the reference pins (0 for none).
func (st *lcoreStore) findLocked(ref string) (*lcoreConnector, int64, *lcoreErr) {
	ref = strings.TrimSpace(ref)
	var pinned int64
	if strings.HasPrefix(ref, "arn:") {
		tail := lcoreArnTail(ref, "network-connector")
		if tail == ref || !strings.HasPrefix(ref, "arn:aws:lambda:"+lcoreRegion+":"+lcoreAccount+":") {
			return nil, 0, lcoreInvalid("%s is not a network connector ARN in this account and Region", ref)
		}
		ref = tail
		if name, ver, ok := strings.Cut(tail, ":"); ok {
			n, err := strconv.ParseInt(ver, 10, 64)
			if err != nil || n < 1 {
				return nil, 0, lcoreInvalid("invalid network connector version %q", ver)
			}
			ref, pinned = name, n
		}
	}
	c := st.connectors[ref]
	if c == nil {
		for _, cand := range st.connectors {
			if cand.id == ref {
				c = cand
				break
			}
		}
	}
	if c == nil {
		return nil, 0, lcoreNotFound("network connector %s not found", ref)
	}
	if pinned > 0 && c.version(pinned) == nil {
		return nil, 0, lcoreNotFound("version %d of network connector %s not found", pinned, c.name)
	}
	return c, pinned, nil
}

func (c *lcoreConnector) version(n int64) *lcoreConnVersion {
	for _, v := range c.versions {
		if v.version == n {
			return v
		}
	}
	return nil
}

// lcoreConnectorUse is what another service needs from a connector it references.
type lcoreConnectorUse struct{ Arn, VersionArn string }

// usable checks that ref names an ACTIVE (or pending) connector that may be
// attached to kind ("WebFunction" or "MicroVm") and returns its ARNs.
func (st *lcoreStore) usable(ref, kind string) (lcoreConnectorUse, *lcoreErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	c, pinned, e := st.findLocked(ref)
	if e != nil {
		return lcoreConnectorUse{}, e
	}
	if !c.deleting.IsZero() {
		return lcoreConnectorUse{}, lcoreConflict("network connector %s is being deleted", c.name)
	}
	v := c.active()
	if pinned > 0 {
		v = c.version(pinned)
	}
	if v == nil {
		v = c.latest()
	}
	if v.state == "INACTIVE" || v.state == "FAILED" {
		return lcoreConnectorUse{}, lcoreConflict("version %d of network connector %s is %s", v.version, c.name, v.state)
	}
	if cfg, ok := v.config.(map[string]any); ok {
		egress := lcoreObj(cfg, "VpcEgressConfiguration")
		if types := lcoreStrings(lcoreList(egress, "AssociatedComputeResourceTypes")); len(types) > 0 && !containsString(types, kind) {
			return lcoreConnectorUse{}, lcoreInvalid("network connector %s is not associated with %s resources", c.name, kind)
		}
	}
	arn := lcoreConnectorArn(c.name)
	return lcoreConnectorUse{Arn: arn, VersionArn: fmt.Sprintf("%s:%d", arn, v.version)}, nil
}

// tagConnector applies fn to a connector's tags (copy-on-write) and returns the result.
func (st *lcoreStore) tagConnector(ref string, fn func(map[string]string) (map[string]string, *lcoreErr)) (map[string]string, *lcoreErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	c, _, e := st.findLocked(ref)
	if e != nil {
		return nil, e
	}
	tags, e := fn(c.tags)
	if e != nil {
		return nil, e
	}
	c.tags = tags
	return tags, nil
}

func lcoreCheckConnectorConfig(cfg map[string]any) *lcoreErr {
	egress := lcoreObj(cfg, "VpcEgressConfiguration")
	if egress == nil {
		return lcoreInvalid("Configuration.VpcEgressConfiguration is required")
	}
	if len(lcoreList(egress, "SubnetIds")) == 0 {
		return lcoreInvalid("VpcEgressConfiguration.SubnetIds must name at least one subnet")
	}
	return nil
}

func (st *lcoreStore) connectorOut(c *lcoreConnector, pinned int64) map[string]any {
	arn := lcoreConnectorArn(c.name)
	out := map[string]any{"Arn": arn, "Name": c.name, "Id": c.id, "State": c.state()}
	shown := c.active()
	if pinned > 0 {
		shown = c.version(pinned)
	}
	if shown == nil {
		shown = c.latest()
	}
	latest := c.latest()
	out["Version"] = float64(shown.version)
	out["VersionArn"] = fmt.Sprintf("%s:%d", arn, shown.version)
	out["LatestVersion"] = float64(latest.version)
	out["LatestVersionArn"] = fmt.Sprintf("%s:%d", arn, latest.version)
	out["Configuration"] = shown.config
	if shown.role != "" {
		out["OperatorRole"] = shown.role
	}
	out["LastModified"] = lcoreISO(latest.modified)
	if len(c.versions) > 1 {
		out["LastUpdateStatus"] = "Successful"
		if latest.state == "PENDING" {
			out["LastUpdateStatus"] = "InProgress"
		}
	}
	return out
}

func (s *Server) lcoreCreateConnector(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	name, token := lcoreStr(in, "Name"), lcoreStr(in, "ClientToken")
	if strings.HasPrefix(name, "arn:") {
		return nil, lcoreInvalid("Name must be a connector name, not an ARN")
	}
	cfg := lcoreObj(in, "Configuration")
	if e := lcoreCheckConnectorConfig(cfg); e != nil {
		return nil, e
	}
	tags, ok := lcoreMergeTags(nil, lcoreObj(in, "Tags"))
	if !ok {
		return nil, lcoreInvalid("at most %d tags are allowed and keys may not start with aws:", lcoreMaxTags)
	}
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if c := st.connectors[name]; c != nil {
		if token != "" && c.createToken == token {
			return st.connectorOut(c, 0), nil
		}
		return nil, lcoreConflict("network connector %s already exists", name)
	}
	if len(st.connectors) >= lcoreMaxConnectors {
		return nil, &lcoreErr{status: http.StatusBadRequest, code: "NetworkConnectorLimitExceededException", msg: fmt.Sprintf("an account may have at most %d network connectors", lcoreMaxConnectors)}
	}
	c := &lcoreConnector{
		name: name, id: "nc-" + randomHex(10), tags: tags, createToken: token,
		versions: []*lcoreConnVersion{{version: 1, config: cfg, role: lcoreStr(in, "OperatorRole"), state: "PENDING", ready: now.Add(st.delay), modified: now}},
	}
	st.connectors[name] = c
	return st.connectorOut(c, 0), nil
}

func (s *Server) lcoreGetConnector(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	c, pinned, e := st.findLocked(lcoreStr(in, "Identifier"))
	if e != nil {
		return nil, e
	}
	return st.connectorOut(c, pinned), nil
}

func (s *Server) lcoreUpdateConnector(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	cfg, hasCfg := in["Configuration"].(map[string]any)
	if hasCfg {
		if e := lcoreCheckConnectorConfig(cfg); e != nil {
			return nil, e
		}
	}
	token := lcoreStr(in, "ClientToken")
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	c, _, e := st.findLocked(lcoreStr(in, "Identifier"))
	if e != nil {
		return nil, e
	}
	if token != "" && token == c.updateToken {
		return st.connectorOut(c, 0), nil
	}
	if !c.deleting.IsZero() {
		return nil, lcoreConflict("network connector %s is being deleted", c.name)
	}
	latest := c.latest()
	if latest.state == "PENDING" {
		return nil, lcoreConflict("an update to network connector %s is in progress", c.name)
	}
	if !hasCfg {
		cfg, _ = latest.config.(map[string]any)
	}
	role := latest.role
	if v, ok := in["OperatorRole"].(string); ok {
		role = v
	}
	if len(c.versions) >= lcoreMaxConnectorVersions {
		// Retire the oldest inactive version to make room; refuse when none is.
		drop := -1
		for i, v := range c.versions {
			if v.state == "INACTIVE" || v.state == "FAILED" {
				drop = i
				break
			}
		}
		if drop < 0 {
			return nil, &lcoreErr{status: http.StatusBadRequest, code: "NetworkConnectorLimitExceededException", msg: fmt.Sprintf("network connector %s has %d versions", c.name, len(c.versions))}
		}
		c.versions = append(append([]*lcoreConnVersion{}, c.versions[:drop]...), c.versions[drop+1:]...)
	}
	next := &lcoreConnVersion{version: latest.version + 1, config: cfg, role: role, state: "PENDING", ready: now.Add(st.delay), modified: now}
	c.versions = append(c.versions, next)
	c.updateToken = token
	out := st.connectorOut(c, 0)
	out["Version"], out["VersionArn"] = float64(next.version), fmt.Sprintf("%s:%d", lcoreConnectorArn(c.name), next.version)
	out["Configuration"] = next.config
	return out, nil
}

func (s *Server) lcoreDeleteConnector(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	c, pinned, e := st.findLocked(lcoreStr(in, "Identifier"))
	if e != nil {
		return nil, e
	}
	if pinned > 0 {
		return nil, lcoreInvalid("delete a network connector by name, ID or unversioned ARN")
	}
	if c.deleting.IsZero() {
		c.deleting = now
	}
	return st.connectorOut(c, 0), nil
}

func (s *Server) lcoreListConnectors(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	want := lcoreStr(in, "State")
	limit, _ := lcoreInt(in, "MaxItems")
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	items := []any{}
	for _, name := range lcoreSortedKeys(st.connectors) {
		c := st.connectors[name]
		if want != "" && c.state() != want {
			continue
		}
		latest := c.latest()
		arn := lcoreConnectorArn(c.name)
		items = append(items, map[string]any{
			"Arn": arn, "Name": c.name, "Id": c.id, "Type": "VPC_EGRESS", "State": c.state(),
			"LastModified": lcoreISO(latest.modified), "LatestVersion": float64(latest.version),
			"LatestVersionArn": fmt.Sprintf("%s:%d", arn, latest.version),
		})
	}
	start, end, next, ok := lcorePage(lcoreStr(in, "Marker"), len(items), limit, 50)
	if !ok {
		return nil, lcoreInvalid("invalid Marker")
	}
	out := map[string]any{"NetworkConnectors": items[start:end]}
	if next != "" {
		out["NextMarker"] = next
	}
	return out, nil
}

func (s *Server) lcoreListConnectorVersions(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lcore
	want := lcoreStr(in, "State")
	limit, _ := lcoreInt(in, "MaxItems")
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	c, _, e := st.findLocked(lcoreStr(in, "Identifier"))
	if e != nil {
		return nil, e
	}
	arn := lcoreConnectorArn(c.name)
	items := []any{}
	for i := len(c.versions) - 1; i >= 0; i-- {
		v := c.versions[i]
		if want != "" && v.state != want {
			continue
		}
		items = append(items, map[string]any{
			"Arn": arn, "VersionArn": fmt.Sprintf("%s:%d", arn, v.version), "Name": c.name, "Id": c.id,
			"Version": float64(v.version), "State": v.state, "LastModified": lcoreISO(v.modified),
		})
	}
	start, end, next, ok := lcorePage(lcoreStr(in, "Marker"), len(items), limit, 50)
	if !ok {
		return nil, lcoreInvalid("invalid Marker")
	}
	out := map[string]any{"NetworkConnectorVersions": items[start:end]}
	if next != "" {
		out["NextMarker"] = next
	}
	return out, nil
}
