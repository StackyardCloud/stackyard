package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stackyard/stackyard/internal/services/eventbridge"
)

// EventBridge V2 publishing: PutEvents and PutRawEvents append to the bus,
// deduplicate, number events, and fan out to the bus's RUNNING subscribers
// whose filters match. Deliveries to other stores happen after the V2 lock
// is released.

// ebv2Pub is one event being published.
type ebv2Pub struct {
	source, detailType string
	resources          []string
	at                 time.Time
	detail             map[string]any // DATA scope
	meta               map[string]any // METADATA scope
	sys                map[string]any // SYSTEM_METADATA scope
	dedupID            string
	envelope           map[string]any
}

type ebv2Delivery struct {
	sqsQueue, v1Bus, body string
	pub                   *ebv2Pub
}

func (b *ebv2Bus) pruneDedup(now time.Time) {
	for id, d := range b.dedup {
		if now.Sub(d.at) > ebv2DedupFor {
			delete(b.dedup, id)
		}
	}
}

// publishLocked records p on b and queues its deliveries. V2 bus targets are
// published to directly, one hop deep (a bus feeding a bus feeding a bus is
// not followed further, which also breaks cycles).
func (st *ebv2Store) publishLocked(b *ebv2Bus, p *ebv2Pub, hop int, out *[]ebv2Delivery) map[string]any {
	now := st.now()
	if p.dedupID != "" {
		if prev, ok := b.dedup[p.dedupID]; ok {
			return map[string]any{"EventId": prev.id, "SequenceNumber": prev.seq, "SuccessCode": "DEDUPLICATED"}
		}
	}
	id := uuid.NewString()
	b.seq++
	seq := fmt.Sprintf("%020d", b.seq)
	if p.dedupID != "" && len(b.dedup) < ebv2MaxDedups {
		b.dedup[p.dedupID] = ebv2Dedup{id: id, seq: seq, at: now}
	}
	env := make(map[string]any, len(p.envelope)+1)
	for k, v := range p.envelope {
		env[k] = v
	}
	env["id"] = id
	b.events = append(b.events, ebv2Event{id: id, seq: seq, envelope: env})
	if len(b.events) > ebv2Retained {
		b.events = append([]ebv2Event(nil), b.events[len(b.events)-ebv2Retained:]...)
	}
	for _, sub := range st.subs {
		if sub.bus != b.arn || sub.state != "RUNNING" || sub.revoked || !ebv2Matches(sub.filter, p) {
			continue
		}
		service, resource := pipesARNService(sub.target)
		switch {
		case service == "events" && strings.HasPrefix(resource, "event-busv2/"):
			if tb := st.buses[sub.target]; hop == 0 && tb != nil && (tb.state == "ACTIVE" || tb.state == "UPDATING") {
				fwd := *p
				fwd.dedupID = ""
				st.publishLocked(tb, &fwd, hop+1, out)
			}
		case service == "events" && strings.HasPrefix(resource, "event-bus/"):
			*out = append(*out, ebv2Delivery{v1Bus: strings.TrimPrefix(resource, "event-bus/"), pub: p})
		case service == "sqs":
			*out = append(*out, ebv2Delivery{sqsQueue: resource, body: ebv2Body(sub, env, p)})
		}
	}
	return map[string]any{"EventId": id, "SequenceNumber": seq, "SuccessCode": "PUBLISHED"}
}

// ebv2Body is what a subscriber's target receives: the constant input of
// UniversalTargetParameters, the bare detail for RAW, else the whole event.
func ebv2Body(sub *ebv2Sub, env map[string]any, p *ebv2Pub) string {
	if u := cborObj(sub.invoke, "UniversalTargetParameters"); u != nil {
		return cborStr(u, "Input")
	}
	var raw []byte
	if cborStr(sub.transformer, "Type") == "RAW" {
		raw, _ = json.Marshal(p.detail)
	} else {
		raw, _ = json.Marshal(env)
	}
	return string(raw)
}

// deliver hands queued events to SQS and EventBridge. A target that has
// gone away since the subscriber was created drops the event, as a
// misconfigured target does in EventBridge (there is no dead-letter queue
// here to send it to).
func (s *Server) ebv2Deliver(deliveries []ebv2Delivery) {
	for _, d := range deliveries {
		if d.sqsQueue != "" {
			_, _ = s.sqs.SendMessage(d.sqsQueue, d.body, nil, nil)
			continue
		}
		detail, _ := json.Marshal(d.pub.detail)
		_, _ = s.eventbridge.PutEvents([]eventbridge.EventEntry{{
			EventBus: d.v1Bus, Source: d.pub.source, DetailType: d.pub.detailType,
			Detail: string(detail), Resources: d.pub.resources, Time: d.pub.at,
		}})
	}
}

// ---- filters ----

// ebv2Matches applies a subscriber's filters: for each scope with filters,
// one of them must match.
func ebv2Matches(filter map[string]any, p *ebv2Pub) bool {
	byScope := map[string][]string{}
	for _, f := range cborList(filter, "Filters") {
		m, _ := f.(map[string]any)
		byScope[cborStr(m, "Scope")] = append(byScope[cborStr(m, "Scope")], cborStr(m, "Pattern"))
	}
	docs := map[string]map[string]any{"DATA": p.detail, "METADATA": p.meta, "SYSTEM_METADATA": p.sys}
	for scope, patterns := range byScope {
		ok := false
		for _, raw := range patterns {
			var pattern map[string]any
			if json.Unmarshal([]byte(raw), &pattern) == nil && ebv2Match(pattern, docs[scope], 0) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// ebv2Match evaluates an EventBridge event pattern: nested objects, value
// lists, and prefix / suffix / exists / anything-but / equals-ignore-case.
func ebv2Match(pattern, doc map[string]any, depth int) bool {
	if depth > 10 {
		return false
	}
	for key, want := range pattern {
		val, present := doc[key]
		switch w := want.(type) {
		case map[string]any:
			sub, ok := val.(map[string]any)
			if !ok || !ebv2Match(w, sub, depth+1) {
				return false
			}
		case []any:
			if !ebv2MatchValue(w, val, present) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func ebv2MatchValue(rules []any, val any, present bool) bool {
	values, ok := val.([]any)
	if !ok {
		values = []any{val}
	}
	anyValue := func(test func(any) bool) bool {
		for _, v := range values {
			if present && test(v) {
				return true
			}
		}
		return false
	}
	for _, rule := range rules {
		op, isOp := rule.(map[string]any)
		if !isOp {
			if anyValue(func(v any) bool { return v == rule }) {
				return true
			}
			continue
		}
		for name, arg := range op {
			s, _ := arg.(string)
			switch name {
			case "exists":
				if b, _ := arg.(bool); b == present {
					return true
				}
			case "prefix":
				if anyValue(func(v any) bool { str, ok := v.(string); return ok && strings.HasPrefix(str, s) }) {
					return true
				}
			case "suffix":
				if anyValue(func(v any) bool { str, ok := v.(string); return ok && strings.HasSuffix(str, s) }) {
					return true
				}
			case "equals-ignore-case":
				if anyValue(func(v any) bool { str, ok := v.(string); return ok && strings.EqualFold(str, s) }) {
					return true
				}
			case "anything-but":
				excluded, ok := arg.([]any)
				if !ok {
					excluded = []any{arg}
				}
				if present && !anyValue(func(v any) bool {
					for _, x := range excluded {
						if v == x {
							return true
						}
					}
					return false
				}) {
					return true
				}
			}
		}
	}
	return false
}

// ---- operations ----

// ebv2Publish runs build for every entry under the V2 lock, then delivers.
func (s *Server) ebv2Publish(busArn string, entries []any, contentDedup bool, build func(entry map[string]any, now time.Time) (*ebv2Pub, map[string]any)) (map[string]any, *cborErr) {
	st := s.eventBridgeV2
	st.mu.Lock()
	st.settleLocked()
	b, err := st.busLocked(busArn)
	if err == nil && b.state != "ACTIVE" && b.state != "UPDATING" {
		err = ebv2State("event bus %s is %s", b.name, b.state)
	}
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	now := st.now()
	b.pruneDedup(now)
	results := make([]any, 0, len(entries))
	failed := 0
	var deliveries []ebv2Delivery
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		p, failure := build(entry, now)
		if failure != nil {
			failed++
			results = append(results, failure)
			continue
		}
		if p.dedupID == "" && contentDedup {
			raw, _ := json.Marshal([]any{p.source, p.detailType, p.resources, p.detail, p.meta})
			sum := sha256.Sum256(raw)
			p.dedupID = hex.EncodeToString(sum[:])
		}
		results = append(results, st.publishLocked(b, p, 0, &deliveries))
	}
	st.mu.Unlock()
	s.ebv2Deliver(deliveries)
	return map[string]any{"FailedEntryCount": float64(failed), "Entries": results}, nil
}

func ebv2Envelope(p *ebv2Pub) {
	p.envelope = map[string]any{
		"version": "0", "detail-type": p.detailType, "source": p.source, "account": ebv2Account,
		"time": p.at.UTC().Format(time.RFC3339), "region": ebv2Region, "resources": cborAnyStrings(p.resources), "detail": p.detail,
	}
	p.meta = map[string]any{
		"source": p.source, "detail-type": p.detailType, "resources": cborAnyStrings(p.resources),
		"account": ebv2Account, "region": ebv2Region,
	}
}

func (s *Server) ebv2PutEvents(req cborRequest) (map[string]any, *cborErr) {
	contentDedup := cborStr(cborObj(req.in, "DeduplicationConfiguration"), "DeduplicationType") == "CONTENT_BASED"
	return s.ebv2Publish(cborStr(req.in, "EventBusArn"), cborList(req.in, "Entries"), contentDedup, func(e map[string]any, now time.Time) (*ebv2Pub, map[string]any) {
		detail := map[string]any{}
		if raw := cborStr(e, "Detail"); raw != "" && json.Unmarshal([]byte(raw), &detail) != nil {
			return nil, map[string]any{"ErrorCode": "MalformedDetail", "ErrorMessage": "Detail is not a JSON object"}
		}
		at, ok := cwoTime(e, "Time")
		if !ok {
			at = now
		}
		sys := cborObj(e, "SystemMetadata")
		p := &ebv2Pub{
			source: cborStr(e, "Source"), detailType: cborStr(e, "DetailType"), resources: cborStrings(e, "Resources"),
			at: at, detail: detail, sys: sys, dedupID: cborStr(sys, "DeduplicationId"),
		}
		ebv2Envelope(p)
		return p, nil
	})
}

func (s *Server) ebv2PutRawEvents(req cborRequest) (map[string]any, *cborErr) {
	contentDedup := cborStr(cborObj(req.in, "DeduplicationConfiguration"), "DeduplicationType") == "CONTENT_BASED"
	return s.ebv2Publish(cborStr(req.in, "EventBusArn"), cborList(req.in, "Entries"), contentDedup, func(e map[string]any, now time.Time) (*ebv2Pub, map[string]any) {
		data, err := base64.StdEncoding.DecodeString(cborStr(e, "Data"))
		if err != nil {
			return nil, map[string]any{"ErrorCode": "MalformedData", "ErrorMessage": "Data is not valid base64"}
		}
		sys := cborObj(e, "SystemMetadata")
		meta := cborObj(e, "Metadata")
		if len(meta) > 50 {
			return nil, map[string]any{"ErrorCode": "InvalidMetadata", "ErrorMessage": "Metadata can have at most 50 entries"}
		}
		detail := map[string]any{}
		if strings.Contains(cborStr(sys, "ContentType"), "json") {
			var v any
			if json.Unmarshal(data, &v) != nil {
				return nil, map[string]any{"ErrorCode": "MalformedData", "ErrorMessage": "Data is not valid JSON for content type " + cborStr(sys, "ContentType")}
			}
			if obj, ok := v.(map[string]any); ok {
				detail = obj
			} else {
				detail = map[string]any{"data": v}
			}
		} else {
			detail = map[string]any{"data": base64.StdEncoding.EncodeToString(data)}
		}
		source, detailType := cborStr(meta, "source"), cborStr(meta, "detail-type")
		if source == "" {
			source = "aws.eventsv2.raw"
		}
		if detailType == "" {
			detailType = "Raw Event"
		}
		p := &ebv2Pub{source: source, detailType: detailType, at: now, detail: detail, sys: sys, dedupID: cborStr(sys, "DeduplicationId")}
		ebv2Envelope(p)
		for k, v := range meta {
			p.meta[k] = v
		}
		p.envelope["content-type"], p.envelope["metadata"] = cborStr(sys, "ContentType"), meta
		return p, nil
	})
}
