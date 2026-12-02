package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

// EventBridge V2 event sources and subscribers.

// ---- event sources ----

type ebv2Source struct {
	ebv2Lifecycle
	name, arn, bus, kind, description string
	config                            map[string]any // without secret values
	authKind, secret, secretArn, url  string
	revoked                           bool
	rotations                         []time.Time
	created, modified                 time.Time
	tags                              map[string]string
}

var ebv2SourceKinds = map[string][2]string{
	"AwsServiceEventsConfiguration": {"aws.service", "AWS_SERVICE_EVENTS"},
	"PartnerEventsConfiguration":    {"aws.partner", "PARTNER_EVENTS"},
	"WebhookEventsConfiguration":    {"webhook", "WEBHOOK_EVENTS"},
}

func (src *ebv2Source) summary() map[string]any {
	return map[string]any{
		"EventSourceArn": src.arn, "Name": src.name, "EventBusArn": src.bus, "Type": ebv2SourceKinds[src.kind][1],
		"State": src.state, "Revoked": src.revoked, "CreationTime": cborEpoch(src.created),
		"LastModifiedTime": cborEpoch(src.modified), "EventSourceAccountId": ebv2Account,
	}
}

func (src *ebv2Source) payload() map[string]any {
	out := src.summary()
	out["Configuration"], out["Description"] = map[string]any{src.kind: src.config}, src.description
	if src.kind == "WebhookEventsConfiguration" {
		out["EventSourceDetails"] = map[string]any{"WebhookDetails": map[string]any{"WebhookUrl": src.url, "SecretArn": src.secretArn}}
	}
	return out
}

// ebv2Config splits a configuration union into its member and body. Webhook
// secrets are returned separately and removed from the stored body.
func ebv2Config(in map[string]any) (kind string, body map[string]any, authKind, secret string, err *cborErr) {
	cfg := cborObj(in, "Configuration")
	if len(cfg) != 1 {
		return "", nil, "", "", ebv2Invalid("Configuration must set exactly one member")
	}
	for k, v := range cfg {
		kind, body = k, cborObj(cfg, k)
		if _, ok := v.(map[string]any); !ok {
			return "", nil, "", "", ebv2Invalid("Configuration." + k + " must be an object")
		}
	}
	if p := cborStr(body, "Pattern"); p != "" {
		var obj map[string]any
		if json.Unmarshal([]byte(p), &obj) != nil {
			return "", nil, "", "", ebv2Invalid("Configuration." + kind + ".Pattern must be a JSON event pattern")
		}
	}
	if kind != "WebhookEventsConfiguration" {
		return kind, body, "", "", nil
	}
	auth := cborObj(body, "AuthConfiguration")
	if len(auth) != 1 {
		return "", nil, "", "", ebv2Invalid("AuthConfiguration must set exactly one member")
	}
	clean := make(map[string]any, len(auth))
	for k := range auth {
		authKind = k
		member := cborObj(auth, k)
		kept := make(map[string]any, len(member))
		for mk, mv := range member {
			if mk == "SecretValue" || mk == "Password" {
				secret, _ = mv.(string)
				continue
			}
			kept[mk] = mv
		}
		if k == "BasicHttpAuthConfiguration" && cborStr(member, "Username") == "" {
			return "", nil, "", "", ebv2Invalid("BasicHttpAuthConfiguration.Username is required")
		}
		clean[k] = kept
	}
	if len(cborList(body, "MetadataHttpHeaders")) > 20 {
		return "", nil, "", "", ebv2Invalid("MetadataHttpHeaders can list at most 20 headers")
	}
	stored := make(map[string]any, len(body))
	for k, v := range body {
		stored[k] = v
	}
	stored["AuthConfiguration"] = clean
	if secret == "" {
		secret = cborRandomID(32)
	}
	return kind, stored, authKind, secret, nil
}

// ebv2PartnerSource checks a partner configuration against EventBridge's
// event sources: the partner source must exist and be ACTIVE. It reads the
// EventBridge store, so call it without the V2 lock.
func (s *Server) ebv2PartnerSource(kind string, body map[string]any) *cborErr {
	if kind != "PartnerEventsConfiguration" {
		return nil
	}
	arn := cborStr(body, "PartnerEventSourceArn")
	_, name, _ := strings.Cut(arn, ":event-source/")
	src, err := s.eventbridge.DescribeEventSource(name)
	if err != nil {
		return ebv2NotFound("partner event source", arn)
	}
	if src.State != "ACTIVE" {
		return ebv2State("partner event source %s is %s", name, src.State)
	}
	return nil
}

func (st *ebv2Store) sourceLocked(arn string) (*ebv2Source, *cborErr) {
	src := st.sources[arn]
	if src == nil {
		return nil, ebv2NotFound("event source", arn)
	}
	return src, nil
}

// activeBusLocked finds a bus that can take new sources and subscribers.
func (st *ebv2Store) activeBusLocked(arn string) (*ebv2Bus, *cborErr) {
	b, err := st.busLocked(arn)
	if err != nil {
		return nil, err
	}
	if b.state != "ACTIVE" && b.state != "UPDATING" {
		return nil, ebv2State("event bus %s is %s", b.name, b.state)
	}
	return b, nil
}

func (s *Server) ebv2CreateEventSource(req cborRequest) (map[string]any, *cborErr) {
	kind, body, authKind, secret, cerr := ebv2Config(req.in)
	if cerr != nil {
		return nil, cerr
	}
	if err := s.ebv2PartnerSource(kind, body); err != nil {
		return nil, err
	}
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if arn, err := st.replayLocked("CreateEventSource", req.in); err != nil {
		return nil, err
	} else if src := st.sources[arn]; arn != "" && src != nil {
		return src.payload(), nil
	}
	b, err := st.activeBusLocked(cborStr(req.in, "EventBusArn"))
	if err != nil {
		return nil, err
	}
	name := cborStr(req.in, "Name")
	for _, other := range st.sources {
		if other.bus == b.arn && other.name == name {
			return nil, cborErrorf(http.StatusConflict, "ResourceAlreadyExistsException", "event bus %s already has an event source named %s", b.name, name)
		}
	}
	tags, err := ebv2Tags(cborObj(req.in, "Tags"))
	if err != nil {
		return nil, err
	}
	if len(st.sources) >= ebv2MaxSources {
		return nil, ebv2Limit("an account can have at most %d event sources", ebv2MaxSources)
	}
	now := st.now()
	src := &ebv2Source{
		name: name, arn: ebv2ARN("event-sourcev2/"+ebv2SourceKinds[kind][0], name), bus: b.arn, kind: kind, description: cborStr(req.in, "Description"),
		config: body, authKind: authKind, secret: secret, created: now, modified: now, tags: tags,
	}
	if kind == "WebhookEventsConfiguration" {
		id := src.arn[strings.LastIndex(src.arn, "/")+1:]
		src.url = "https://" + id + ".webhooks.eventsv2." + ebv2Region + ".on.aws/"
		src.secretArn = "arn:aws:secretsmanager:" + ebv2Region + ":" + ebv2Account + ":secret:events-webhook/" + id + "-" + cborRandomID(6)
	}
	src.schedule(now, st.step, "CREATING", "ACTIVE")
	st.sources[src.arn] = src
	st.tokens.remember("CreateEventSource", cborStr(req.in, "ClientToken"), req.in, src.arn)
	return src.payload(), nil
}

func (s *Server) ebv2DescribeEventSource(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	src, err := st.sourceLocked(cborStr(req.in, "EventSourceArn"))
	if err != nil {
		return nil, err
	}
	return src.payload(), nil
}

func (s *Server) ebv2UpdateEventSource(req cborRequest) (map[string]any, *cborErr) {
	var kind, authKind, secret string
	var body map[string]any
	if req.in["Configuration"] != nil {
		var cerr *cborErr
		if kind, body, authKind, secret, cerr = ebv2Config(req.in); cerr != nil {
			return nil, cerr
		}
		if err := s.ebv2PartnerSource(kind, body); err != nil {
			return nil, err
		}
	}
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	src, err := st.sourceLocked(cborStr(req.in, "EventSourceArn"))
	if err != nil {
		return nil, err
	}
	if src.revoked {
		return nil, ebv2State("event source %s was revoked", src.name)
	}
	if src.state != "ACTIVE" && src.state != "UPDATE_FAILED" {
		return nil, ebv2State("event source %s is %s", src.name, src.state)
	}
	if body != nil {
		if kind != src.kind {
			return nil, ebv2Invalid("an event source's configuration type can't change")
		}
		// A webhook keeps its secret unless the new configuration sets one.
		if kind == "WebhookEventsConfiguration" && authKind == src.authKind && !ebv2SetsSecret(req.in, kind) {
			secret = src.secret
		}
		src.config, src.authKind, src.secret = body, authKind, secret
	}
	if d, ok := req.in["Description"].(string); ok {
		src.description = d
	}
	src.modified = st.now()
	src.schedule(src.modified, st.step, "UPDATING", "ACTIVE")
	out := src.summary()
	delete(out, "Type")
	return out, nil
}

func ebv2SetsSecret(in map[string]any, kind string) bool {
	for _, member := range cborObj(cborObj(cborObj(in, "Configuration"), kind), "AuthConfiguration") {
		m, _ := member.(map[string]any)
		if cborStr(m, "SecretValue") != "" || cborStr(m, "Password") != "" {
			return true
		}
	}
	return false
}

func (s *Server) ebv2DeleteEventSource(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	src, err := st.sourceLocked(cborStr(req.in, "EventSourceArn"))
	if err != nil {
		return nil, err
	}
	if src.state == "DELETING" || src.state == "CREATING" {
		return nil, ebv2State("event source %s is %s", src.name, src.state)
	}
	src.schedule(st.now(), st.step, "DELETING", "DELETED")
	return map[string]any{}, nil
}

func (s *Server) ebv2ListEventSources(req cborRequest) (map[string]any, *cborErr) {
	bus, prefix := cborStr(req.in, "EventBusArn"), cborStr(req.in, "NamePrefix")
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if bus != "" {
		if _, err := st.busLocked(bus); err != nil {
			return nil, err
		}
	}
	matched := []*ebv2Source{}
	for _, src := range st.sources {
		if (bus == "" || src.bus == bus) && strings.HasPrefix(src.name, prefix) {
			matched = append(matched, src)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].name+matched[i].arn < matched[j].name+matched[j].arn })
	page, next, err := ebv2Page(req.in, matched)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, src := range page {
		items = append(items, src.summary())
	}
	return map[string]any{"EventSources": items, "NextToken": next}, nil
}

// ebv2CredentialFor maps a webhook auth configuration to its credential member.
var ebv2CredentialFor = map[string]string{
	"StaticTokenAuthConfiguration": "StaticTokenSecretValue",
	"BasicHttpAuthConfiguration":   "BasicHttpPassword",
	"HmacAuthConfiguration":        "HmacSecretValue",
}

func (s *Server) ebv2RotateWebhookCredentials(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	src, err := st.sourceLocked(cborStr(req.in, "EventSourceArn"))
	if err != nil {
		return nil, err
	}
	if src.kind != "WebhookEventsConfiguration" {
		return nil, ebv2Invalid("only webhook event sources have credentials")
	}
	if arn, err := st.replayLocked("RotateWebhookCredentials", req.in); err != nil {
		return nil, err
	} else if arn != "" {
		return map[string]any{"SecretArn": src.secretArn}, nil
	}
	if src.revoked || (src.state != "ACTIVE" && src.state != "UPDATING" && src.state != "UPDATE_FAILED") {
		return nil, ebv2State("event source %s can't rotate credentials now", src.name)
	}
	secret := cborRandomID(32)
	if cred := cborObj(req.in, "Credential"); cred != nil {
		want := ebv2CredentialFor[src.authKind]
		if len(cred) != 1 || cborStr(cred, want) == "" {
			return nil, ebv2Invalid("Credential must set " + want + " for this event source")
		}
		secret = cborStr(cred, want)
	}
	now := st.now()
	recent := []time.Time{}
	for _, at := range src.rotations {
		if now.Sub(at) < 24*time.Hour {
			recent = append(recent, at)
		}
	}
	if len(recent) >= ebv2MaxRotates {
		return nil, ebv2Limit("event source %s was rotated %d times in the last 24 hours", src.name, ebv2MaxRotates)
	}
	src.rotations, src.secret, src.modified = append(recent, now), secret, now
	st.tokens.remember("RotateWebhookCredentials", cborStr(req.in, "ClientToken"), req.in, src.arn)
	return map[string]any{"SecretArn": src.secretArn}, nil
}

// ---- subscribers ----

type ebv2Sub struct {
	name, arn, bus, target, description, kind, start, state string
	invoke, filter, pit, batch, transformer, retry          map[string]any
	onFailure, logCfg                                       map[string]any
	revoked                                                 bool
	msk                                                     bool
	mskReady                                                time.Time
	created, modified                                       time.Time
	tags                                                    map[string]string
}

func (sub *ebv2Sub) details(now time.Time) map[string]any {
	if !sub.msk {
		return nil
	}
	state := "PROVISIONING"
	if !now.Before(sub.mskReady) {
		state = "ACTIVE"
	}
	return map[string]any{"MskDetails": map[string]any{"ConnectivityState": state}}
}

func (sub *ebv2Sub) payload(now time.Time) map[string]any {
	out := sub.summary()
	for k, v := range map[string]map[string]any{
		"InvokeConfiguration": sub.invoke, "FilterConfiguration": sub.filter, "PointInTimeConfiguration": sub.pit,
		"BatchConfiguration": sub.batch, "Transformer": sub.transformer, "RetryPolicy": sub.retry,
		"OnFailureConfiguration": sub.onFailure, "LogConfiguration": sub.logCfg, "SubscriberDetails": sub.details(now),
	} {
		if v != nil {
			out[k] = v
		}
	}
	out["Description"], out["StartingPosition"] = sub.description, sub.start
	return out
}

func (sub *ebv2Sub) summary() map[string]any {
	return map[string]any{
		"SubscriberArn": sub.arn, "Name": sub.name, "EventBusArn": sub.bus, "TargetArn": sub.target, "Type": sub.kind,
		"Revoked": sub.revoked, "State": sub.state, "CreationTime": cborEpoch(sub.created), "LastModifiedTime": cborEpoch(sub.modified),
		"SubscriberAccountId": ebv2Account,
	}
}

// ebv2ParamServices lists the target services each parameter block serves.
var ebv2ParamServices = map[string][]string{
	"LambdaParameters": {"lambda"}, "SqsParameters": {"sqs"}, "SnsParameters": {"sns"}, "KinesisParameters": {"kinesis"},
	"StepFunctionsParameters": {"states"}, "HttpParameters": {"execute-api", "events"}, "EventBusV2Parameters": {"events"},
	"MskParameters": {"kafka"}, "UniversalTargetParameters": nil,
}

// ebv2CheckTarget checks the parameter block against the target and that the
// target exists in its store (EventBridge buses and API destinations, SQS,
// SNS, Lambda, ...). V2 bus targets are reported for a check under the V2
// lock. Call it without the V2 lock.
func (s *Server) ebv2CheckTarget(target string, invoke map[string]any) (v2Bus bool, err *cborErr) {
	service, resource := pipesARNService(target)
	block := ""
	for k := range invoke {
		if _, ok := ebv2ParamServices[k]; ok {
			if block != "" {
				return false, ebv2Invalid("InvokeConfiguration can set only one parameters block")
			}
			block = k
		}
	}
	if allowed := ebv2ParamServices[block]; block != "" && allowed != nil && !cwoHas(allowed, service) {
		return false, ebv2Invalid(block + " doesn't apply to a " + service + " target")
	}
	switch {
	case block == "EventBusV2Parameters" && !strings.HasPrefix(resource, "event-busv2/"),
		block == "HttpParameters" && service == "events" && !strings.HasPrefix(resource, "api-destination/"):
		return false, ebv2Invalid(block + " doesn't apply to target " + target)
	case service == "events" && strings.HasPrefix(resource, "event-busv2/"):
		return true, nil
	case service == "events" && strings.HasPrefix(resource, "event-bus/"):
		if _, err := s.eventbridge.DescribeEventBus(strings.TrimPrefix(resource, "event-bus/")); err != nil {
			return false, ebv2NotFound("event bus", target)
		}
	case service == "events" && strings.HasPrefix(resource, "api-destination/"):
		name, _, _ := strings.Cut(strings.TrimPrefix(resource, "api-destination/"), "/")
		if _, err := s.eventbridge.DescribeApiDestination(name); err != nil {
			return false, ebv2NotFound("API destination", target)
		}
	case !s.pipesResourceExists(target):
		return false, ebv2NotFound("target", target)
	}
	return false, nil
}

func ebv2CheckFilters(filter map[string]any) *cborErr {
	for _, f := range cborList(filter, "Filters") {
		m, _ := f.(map[string]any)
		var obj map[string]any
		if json.Unmarshal([]byte(cborStr(m, "Pattern")), &obj) != nil {
			return ebv2Invalid("FilterConfiguration.Filters[].Pattern must be a JSON event pattern")
		}
	}
	return nil
}

func (st *ebv2Store) subLocked(arn string) (*ebv2Sub, *cborErr) {
	sub := st.subs[arn]
	if sub == nil {
		return nil, ebv2NotFound("subscriber", arn)
	}
	return sub, nil
}

func (s *Server) ebv2CreateSubscriber(req cborRequest) (map[string]any, *cborErr) {
	invoke := cborObj(req.in, "InvokeConfiguration")
	target := cborStr(invoke, "TargetArn")
	v2Target, cerr := s.ebv2CheckTarget(target, invoke)
	if cerr != nil {
		return nil, cerr
	}
	filter, pit := cborObj(req.in, "FilterConfiguration"), cborObj(req.in, "PointInTimeConfiguration")
	if err := ebv2CheckFilters(filter); err != nil {
		return nil, err
	}
	start := cborStr(req.in, "StartingPosition")
	if start == "" {
		start = "LATEST"
	}
	if (start == "POINT_IN_TIME") != (pit != nil) {
		return nil, ebv2Invalid("PointInTimeConfiguration goes with StartingPosition POINT_IN_TIME and only with it")
	}
	if cborStr(pit, "PointType") == "TIMESTAMP" && pit["StartingPoint"] == nil {
		return nil, ebv2Invalid("PointInTimeConfiguration.StartingPoint is required for TIMESTAMP")
	}
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	now := st.now()
	if arn, err := st.replayLocked("CreateSubscriber", req.in); err != nil {
		return nil, err
	} else if sub := st.subs[arn]; arn != "" && sub != nil {
		return sub.payload(now), nil
	}
	b, err := st.activeBusLocked(cborStr(req.in, "EventBusArn"))
	if err != nil {
		return nil, err
	}
	if v2Target && st.buses[target] == nil {
		return nil, ebv2NotFound("event bus", target)
	}
	name := cborStr(req.in, "Name")
	for _, other := range st.subs {
		if other.bus == b.arn && other.name == name {
			return nil, cborErrorf(http.StatusConflict, "ResourceAlreadyExistsException", "event bus %s already has a subscriber named %s", b.name, name)
		}
	}
	tags, err := ebv2Tags(cborObj(req.in, "Tags"))
	if err != nil {
		return nil, err
	}
	if len(st.subs) >= ebv2MaxSubscribers {
		return nil, ebv2Limit("an account can have at most %d subscribers", ebv2MaxSubscribers)
	}
	sub := &ebv2Sub{
		name: name, arn: ebv2ARN("subscriber", name), bus: b.arn, target: target, description: cborStr(req.in, "Description"),
		kind: cborStr(req.in, "Type"), start: start, state: cborStr(req.in, "State"),
		invoke: invoke, filter: filter, pit: pit, batch: cborObj(req.in, "BatchConfiguration"), transformer: cborObj(req.in, "Transformer"),
		retry: cborObj(req.in, "RetryPolicy"), onFailure: cborObj(req.in, "OnFailureConfiguration"), logCfg: cborObj(req.in, "LogConfiguration"),
		msk: invoke["MskParameters"] != nil, mskReady: now.Add(st.step), created: now, modified: now, tags: tags,
	}
	if sub.kind == "" {
		sub.kind = "UNORDERED"
	}
	if sub.state == "" {
		sub.state = "RUNNING"
	}
	st.subs[sub.arn] = sub
	st.tokens.remember("CreateSubscriber", cborStr(req.in, "ClientToken"), req.in, sub.arn)
	return sub.payload(now), nil
}

func (s *Server) ebv2DescribeSubscriber(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sub, err := st.subLocked(cborStr(req.in, "SubscriberArn"))
	if err != nil {
		return nil, err
	}
	return sub.payload(st.now()), nil
}

func (s *Server) ebv2UpdateSubscriber(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	sub, err := st.subLocked(cborStr(req.in, "SubscriberArn"))
	var target string
	if err == nil {
		target = sub.target
	}
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var invoke map[string]any
	if update := cborObj(req.in, "InvokeConfiguration"); update != nil {
		invoke = make(map[string]any, len(update)+1)
		for k, v := range update {
			invoke[k] = v
		}
		invoke["TargetArn"] = target
		if _, err := s.ebv2CheckTarget(target, invoke); err != nil {
			return nil, err
		}
	}
	filter := cborObj(req.in, "FilterConfiguration")
	if err := ebv2CheckFilters(filter); err != nil {
		return nil, err
	}
	state := cborStr(req.in, "State")
	if cborStr(req.in, "ResumePosition") != "" && state != "RUNNING" {
		return nil, ebv2Invalid("ResumePosition applies only when State is RUNNING")
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if sub, err = st.subLocked(sub.arn); err != nil {
		return nil, err
	}
	if sub.revoked {
		return nil, ebv2State("subscriber %s was revoked", sub.name)
	}
	if invoke != nil {
		sub.invoke, sub.msk = invoke, invoke["MskParameters"] != nil
	}
	if filter != nil {
		sub.filter = filter
	}
	for key, field := range map[string]*map[string]any{
		"BatchConfiguration": &sub.batch, "Transformer": &sub.transformer, "RetryPolicy": &sub.retry,
		"OnFailureConfiguration": &sub.onFailure, "LogConfiguration": &sub.logCfg,
	} {
		if v := cborObj(req.in, key); v != nil {
			*field = v
		}
	}
	if d, ok := req.in["Description"].(string); ok {
		sub.description = d
	}
	if state != "" {
		sub.state = state
	}
	sub.modified = st.now()
	out := sub.payload(sub.modified)
	return out, nil
}

func (s *Server) ebv2DeleteSubscriber(req cborRequest) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	sub, err := st.subLocked(cborStr(req.in, "SubscriberArn"))
	if err != nil {
		return nil, err
	}
	delete(st.subs, sub.arn)
	return map[string]any{}, nil
}

func (s *Server) ebv2ListSubscribers(req cborRequest) (map[string]any, *cborErr) {
	bus, prefix := cborStr(req.in, "EventBusArn"), cborStr(req.in, "NamePrefix")
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	if bus != "" {
		if _, err := st.busLocked(bus); err != nil {
			return nil, err
		}
	}
	matched := []*ebv2Sub{}
	for _, sub := range st.subs {
		if (bus == "" || sub.bus == bus) && strings.HasPrefix(sub.name, prefix) {
			matched = append(matched, sub)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].name+matched[i].arn < matched[j].name+matched[j].arn })
	page, next, err := ebv2Page(req.in, matched)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, sub := range page {
		items = append(items, sub.summary())
	}
	return map[string]any{"Subscribers": items, "NextToken": next}, nil
}

// ebv2RevokeResource withdraws a subscriber or event source for good.
func (s *Server) ebv2RevokeResource(req cborRequest) (map[string]any, *cborErr) {
	arn := cborStr(req.in, "Arn")
	st := s.eventBridgeV2
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked()
	switch {
	case st.subs[arn] != nil:
		st.subs[arn].revoked = true
	case st.sources[arn] != nil:
		st.sources[arn].revoked = true
	default:
		return nil, ebv2NotFound("resource", arn)
	}
	return map[string]any{"Arn": arn}, nil
}
