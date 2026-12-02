package server

import (
	"fmt"
	"time"
)

// Multiplexes (CREATING -> IDLE, STARTING -> RUNNING, STOPPING -> IDLE,
// DELETING -> DELETED), their programs, offerings and reservations, the
// account configuration and channel engine versions.

var mlvMultiplexHandlers = map[string]mlvHandler{
	"CreateMultiplex": (*Server).mlvCreateMultiplex, "DescribeMultiplex": (*Server).mlvDescribeMultiplex,
	"ListMultiplexes": (*Server).mlvListMultiplexes, "UpdateMultiplex": (*Server).mlvUpdateMultiplex,
	"DeleteMultiplex": (*Server).mlvDeleteMultiplex, "StartMultiplex": (*Server).mlvStartMultiplex,
	"StopMultiplex": (*Server).mlvStopMultiplex, "ListMultiplexAlerts": (*Server).mlvListMultiplexAlerts,
	"CreateMultiplexProgram": (*Server).mlvCreateProgram, "DescribeMultiplexProgram": (*Server).mlvDescribeProgram,
	"ListMultiplexPrograms": (*Server).mlvListPrograms, "UpdateMultiplexProgram": (*Server).mlvUpdateProgram,
	"DeleteMultiplexProgram": (*Server).mlvDeleteProgram,
	"ListOfferings":          (*Server).mlvListOfferings, "DescribeOffering": (*Server).mlvDescribeOffering,
	"PurchaseOffering": (*Server).mlvPurchaseOffering, "ListReservations": (*Server).mlvListReservations,
	"DescribeReservation": (*Server).mlvDescribeReservation, "UpdateReservation": (*Server).mlvUpdateReservation,
	"DeleteReservation":            (*Server).mlvDeleteReservation,
	"DescribeAccountConfiguration": (*Server).mlvDescribeAccount, "UpdateAccountConfiguration": (*Server).mlvUpdateAccount,
	"ListVersions": (*Server).mlvListVersions,
}

func mlvMultiplexSettings(m map[string]any) *mlvErr {
	bitrate, reserved, tsid := rjdInt(m, "transportStreamBitrate"), rjdInt(m, "transportStreamReservedBitrate"), m["transportStreamId"]
	if bitrate < 1000000 || bitrate > 100000000 {
		return mlvInvalid("multiplexSettings.transportStreamBitrate", "transport stream bitrates run from 1000000 to 100000000")
	}
	if reserved >= bitrate {
		return mlvInvalid("multiplexSettings.transportStreamReservedBitrate", "the reserved bitrate must be below the transport stream bitrate")
	}
	if n, ok := tsid.(float64); !ok || n < 0 || n > 65535 {
		return mlvInvalid("multiplexSettings.transportStreamId", "transport stream IDs run from 0 to 65535")
	}
	return nil
}

func (st *mlvStore) shapeMultiplex(r *mlvRes) map[string]any {
	out := r.shape()
	out["programCount"] = len(st.list("program", r.id))
	out["pipelinesRunningCount"] = 0
	if r.state() == "RUNNING" {
		out["pipelinesRunningCount"] = 2
	}
	out["destinations"] = []any{}
	return out
}

func (s *Server) mlvCreateMultiplex(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	zones := rjdStrings(in, "availabilityZones")
	if len(zones) != 2 || zones[0] == zones[1] {
		return nil, mlvInvalid("availabilityZones", "a multiplex needs two different Availability Zones")
	}
	if err := mlvMultiplexSettings(rjdMap(in, "multiplexSettings")); err != nil {
		return nil, err
	}
	tags, err := mlvTagsIn(rjdMap(in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(in, "requestId")); r != nil {
		return map[string]any{"multiplex": st.shapeMultiplex(r)}, nil
	}
	id := st.newID("multiplex", "")
	r, err := st.add("multiplex", "", id, mlvArn("multiplex:"+id), mlvPick(in, "name", "availabilityZones", "multiplexSettings"), tags)
	if err != nil {
		return nil, err
	}
	r.begin("state", "CREATING", "IDLE", time.Now().Add(st.settle))
	st.remember(req.op, rjdStr(in, "requestId"), r)
	return map[string]any{"multiplex": st.shapeMultiplex(r)}, nil
}

func (s *Server) mlvDescribeMultiplex(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("multiplex", "", rjdStr(req.in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	return st.shapeMultiplex(r), nil
}

func (s *Server) mlvListMultiplexes(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("multiplex", "") {
		out := st.shapeMultiplex(r)
		out["multiplexSettings"] = mlvPick(rjdMap(r.doc, "multiplexSettings"), "transportStreamBitrate")
		items = append(items, out)
	}
	return mlvPage(req.in, items, "multiplexes")
}

func (s *Server) mlvUpdateMultiplex(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("multiplex", "", rjdStr(in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	if r.state() != "IDLE" {
		return nil, mlvConflict("multiplex %s is %s; it must be IDLE", r.id, r.state())
	}
	doc := mlvMerge(r.doc, in, "name", "packetIdentifiersMapping")
	if set := rjdMap(in, "multiplexSettings"); set != nil {
		merged := mlvMerge(rjdMap(r.doc, "multiplexSettings"), set, "maximumVideoBufferDelayMilliseconds", "transportStreamBitrate", "transportStreamId", "transportStreamReservedBitrate")
		if err := mlvMultiplexSettings(merged); err != nil {
			return nil, err
		}
		doc["multiplexSettings"] = merged
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return map[string]any{"multiplex": st.shapeMultiplex(r)}, nil
}

func (st *mlvStore) startMultiplex(r *mlvRes) *mlvErr {
	if r.state() != "IDLE" {
		return mlvConflict("multiplex %s is %s; only IDLE multiplexes can start", r.id, r.state())
	}
	if len(st.list("program", r.id)) == 0 {
		return mlvBad("multiplex %s has no programs", r.id)
	}
	now := time.Now().UTC()
	r.begin("state", "STARTING", "RUNNING", now.Add(st.settle))
	r.started, r.stopped = now.Add(st.settle), time.Time{}
	return nil
}

func (st *mlvStore) stopMultiplex(r *mlvRes) *mlvErr {
	if s := r.state(); s != "RUNNING" && s != "STARTING" {
		return mlvConflict("multiplex %s is %s; only running multiplexes can stop", r.id, s)
	}
	r.begin("state", "STOPPING", "IDLE", time.Now().Add(st.settle))
	r.stopped = time.Now().UTC()
	return nil
}

func (st *mlvStore) deleteMultiplex(r *mlvRes) *mlvErr {
	if r.state() != "IDLE" {
		return mlvConflict("multiplex %s is %s; stop it before deleting it", r.id, r.state())
	}
	if n := len(st.list("program", r.id)); n > 0 {
		return mlvConflict("multiplex %s still has %d programs", r.id, n)
	}
	r.begin("state", "DELETING", "DELETED", time.Now().Add(st.settle))
	return nil
}

func (s *Server) mlvMultiplexOp(req mlvRequest, fn func(*mlvStore, *mlvRes) *mlvErr) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("multiplex", "", rjdStr(req.in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	if err := fn(st, r); err != nil {
		return nil, err
	}
	return st.shapeMultiplex(r), nil
}

func (s *Server) mlvStartMultiplex(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvMultiplexOp(req, (*mlvStore).startMultiplex)
}

func (s *Server) mlvStopMultiplex(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvMultiplexOp(req, (*mlvStore).stopMultiplex)
}

func (s *Server) mlvDeleteMultiplex(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvMultiplexOp(req, (*mlvStore).deleteMultiplex)
}

// ListMultiplexAlerts: a running multiplex raises an input-loss alert per
// pipeline for each program whose channel isn't running.
func (s *Server) mlvListMultiplexAlerts(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("multiplex", "", rjdStr(req.in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	var alerts []any
	if r.state() == "RUNNING" {
		for _, p := range st.list("program", r.id) {
			if ch, _ := st.get("channel", "", st.programChannel(r.id, p.id)); ch != nil && ch.state() == "RUNNING" {
				continue
			}
			for _, pipe := range mlvPipelines("STANDARD") {
				alerts = append(alerts, map[string]any{"alertType": "PROGRAM_INPUT_LOSS", "id": r.id + "-" + p.id + "-" + pipe,
					"message": fmt.Sprintf("Program %s receives no input", p.id), "pipelineId": pipe, "setTimestamp": mlvTime(r.started), "state": "SET"})
			}
		}
	}
	return mlvAlerts(req.in, alerts)
}

// Programs.

func (st *mlvStore) programSettings(mx *mlvRes, self string, set map[string]any) *mlvErr {
	n, ok := set["programNumber"].(float64)
	if !ok || n < 0 || n > 65535 {
		return mlvInvalid("multiplexProgramSettings.programNumber", "program numbers run from 0 to 65535")
	}
	for _, p := range st.list("program", mx.id) {
		if p.id != self && rjdMap(p.doc, "multiplexProgramSettings")["programNumber"] == n {
			return mlvConflict("multiplex %s already has program number %v", mx.id, n)
		}
	}
	return nil
}

func (st *mlvStore) shapeProgram(r *mlvRes) map[string]any {
	out := r.shape()
	out["programName"] = r.id
	n := rjdInt(rjdMap(r.doc, "multiplexProgramSettings"), "programNumber")
	base := 480 + (n%100)*10
	out["packetIdentifiersMap"] = map[string]any{"pmtPid": base, "videoPid": base + 1, "audioPids": []any{base + 2, base + 3},
		"pcrPid": base + 1, "scte35Pid": base + 4, "timedMetadataPid": base + 5}
	details := []any{}
	if mx, _ := st.get("multiplex", "", r.parent); mx != nil && mx.state() == "RUNNING" {
		for _, p := range mlvPipelines("STANDARD") {
			details = append(details, map[string]any{"pipelineId": p, "activeChannelPipeline": p})
		}
	}
	out["pipelineDetails"] = details
	if ch := st.programChannel(r.parent, r.id); ch != "" {
		out["channelId"] = ch
	}
	return out
}

func (s *Server) mlvCreateProgram(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(in, "requestId")); r != nil {
		return map[string]any{"multiplexProgram": st.shapeProgram(r)}, nil
	}
	mx, err := st.live("multiplex", "", rjdStr(in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	name := rjdStr(in, "programName")
	if _, err := st.live("program", mx.id, name); err == nil {
		return nil, mlvConflict("multiplex %s already has a program named %s", mx.id, name)
	}
	if len(st.list("program", mx.id)) >= mlvMaxPrograms {
		return nil, mlvBad("a multiplex can have at most %d programs", mlvMaxPrograms)
	}
	if err := st.programSettings(mx, "", rjdMap(in, "multiplexProgramSettings")); err != nil {
		return nil, err
	}
	if old := st.items[mlvKey("program", mx.id, name)]; old != nil {
		st.drop(mlvKey("program", mx.id, name), old)
	}
	r, err := st.add("program", mx.id, name, mlvArn("multiplexprogram:"+mx.id+"/"+name), mlvPick(in, "multiplexProgramSettings"), map[string]string{})
	if err != nil {
		return nil, err
	}
	st.remember(req.op, rjdStr(in, "requestId"), r)
	return map[string]any{"multiplexProgram": st.shapeProgram(r)}, nil
}

func (s *Server) mlvDescribeProgram(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("program", rjdStr(req.in, "MultiplexId"), rjdStr(req.in, "ProgramName"))
	if err != nil {
		return nil, err
	}
	return st.shapeProgram(r), nil
}

func (s *Server) mlvListPrograms(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	mx, err := st.live("multiplex", "", rjdStr(req.in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	var items []any
	for _, p := range st.list("program", mx.id) {
		items = append(items, mlvPick(st.shapeProgram(p), "programName", "channelId"))
	}
	return mlvPage(req.in, items, "multiplexPrograms")
}

func (s *Server) mlvUpdateProgram(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	mx, err := st.live("multiplex", "", rjdStr(req.in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	r, err := st.live("program", mx.id, rjdStr(req.in, "ProgramName"))
	if err != nil {
		return nil, err
	}
	if set := rjdMap(req.in, "multiplexProgramSettings"); set != nil {
		if err := st.programSettings(mx, r.id, set); err != nil {
			return nil, err
		}
		if err := st.replace(r, map[string]any{"multiplexProgramSettings": set}); err != nil {
			return nil, err
		}
	}
	return map[string]any{"multiplexProgram": st.shapeProgram(r)}, nil
}

func (s *Server) mlvDeleteProgram(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	mx, err := st.live("multiplex", "", rjdStr(req.in, "MultiplexId"))
	if err != nil {
		return nil, err
	}
	r, err := st.live("program", mx.id, rjdStr(req.in, "ProgramName"))
	if err != nil {
		return nil, err
	}
	if mx.state() != "IDLE" {
		return nil, mlvConflict("multiplex %s is %s; programs can be deleted only while it is IDLE", mx.id, mx.state())
	}
	if ch := st.programChannel(mx.id, r.id); ch != "" {
		return nil, mlvConflict("channel %s still sends to program %s", ch, r.id)
	}
	out := st.shapeProgram(r)
	r.set("state", "DELETED")
	return out, nil
}

// Offerings and reservations.

// mlvOfferings is the reservation catalog: 12-month, no-upfront channel
// offerings by codec, resolution and class.
var mlvOfferings = func() []map[string]any {
	var out []map[string]any
	i := 0
	for _, codec := range []string{"AVC", "HEVC"} {
		for _, res := range []struct{ name, bitrate string }{{"SD", "MAX_10_MBPS"}, {"HD", "MAX_20_MBPS"}, {"UHD", "MAX_50_MBPS"}} {
			for _, class := range []string{"STANDARD", "SINGLE_PIPELINE"} {
				i++
				id := fmt.Sprintf("8765%04d", i)
				out = append(out, map[string]any{
					"arn": mlvArn("offering:" + id), "offeringId": id, "currencyCode": "USD", "duration": 12, "durationUnits": "MONTHS",
					"fixedPrice": 0.0, "usagePrice": 0.5 * float64(i), "offeringType": "NO_UPFRONT", "region": mlvRegion,
					"offeringDescription": fmt.Sprintf("%s %s %s channel, 12 months", class, res.name, codec),
					"resourceSpecification": map[string]any{"channelClass": class, "codec": codec, "maximumBitrate": res.bitrate,
						"maximumFramerate": "MAX_30_FPS", "resolution": res.name, "resourceType": "CHANNEL", "videoQuality": "STANDARD"},
				})
			}
		}
	}
	return out
}()

var mlvSpecFilters = map[string]string{"ChannelClass": "channelClass", "Codec": "codec", "MaximumBitrate": "maximumBitrate",
	"MaximumFramerate": "maximumFramerate", "Resolution": "resolution", "ResourceType": "resourceType",
	"SpecialFeature": "specialFeature", "VideoQuality": "videoQuality"}

func mlvSpecMatches(in, item map[string]any) bool {
	spec := rjdMap(item, "resourceSpecification")
	for q, member := range mlvSpecFilters {
		if v := rjdStr(in, q); v != "" && rjdStr(spec, member) != v {
			return false
		}
	}
	if d := rjdStr(in, "Duration"); d != "" && fmt.Sprint(item["duration"]) != d {
		return false
	}
	return true
}

func mlvOffering(id string) map[string]any {
	for _, o := range mlvOfferings {
		if o["offeringId"] == id {
			return o
		}
	}
	return nil
}

func (s *Server) mlvListOfferings(req mlvRequest) (map[string]any, *mlvErr) {
	var items []any
	for _, o := range mlvOfferings {
		if mlvSpecMatches(req.in, o) {
			items = append(items, o)
		}
	}
	return mlvPage(req.in, items, "offerings")
}

func (s *Server) mlvDescribeOffering(req mlvRequest) (map[string]any, *mlvErr) {
	o := mlvOffering(rjdStr(req.in, "OfferingId"))
	if o == nil {
		return nil, mlvNotFound("offering %s does not exist", rjdStr(req.in, "OfferingId"))
	}
	return o, nil
}

func shapeMlvReservation(r *mlvRes) map[string]any {
	out := r.shape()
	out["reservationId"] = r.id
	end, _ := time.Parse(time.RFC3339, rjdStr(r.doc, "end"))
	switch {
	case r.deleted():
		out["state"] = "DELETED"
	case time.Now().After(end):
		out["state"] = "EXPIRED"
	default:
		out["state"] = "ACTIVE"
	}
	return out
}

func (s *Server) mlvPurchaseOffering(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	o := mlvOffering(rjdStr(in, "OfferingId"))
	if o == nil {
		return nil, mlvNotFound("offering %s does not exist", rjdStr(in, "OfferingId"))
	}
	count := rjdInt(in, "count")
	if count < 1 || count > 100 {
		return nil, mlvBad("count must be from 1 to 100")
	}
	start := time.Now().UTC()
	if raw := rjdStr(in, "start"); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return nil, mlvBad("start must be an ISO 8601 UTC timestamp")
		}
		start = t.UTC()
	}
	tags, err := mlvTagsIn(rjdMap(in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.mediaLive
	defer st.lock()()
	if r := st.token(req.op, rjdStr(in, "requestId")); r != nil {
		return map[string]any{"reservation": shapeMlvReservation(r)}, nil
	}
	doc := mlvCopy(o)
	delete(doc, "arn")
	doc["count"], doc["name"], doc["start"] = count, rjdStr(in, "name"), mlvTime(start)
	doc["end"] = mlvTime(start.AddDate(0, 12, 0))
	doc["renewalSettings"] = mlvMerge(map[string]any{"automaticRenewal": "DISABLED"}, rjdMap(in, "renewalSettings"), "automaticRenewal", "renewalCount")
	id := st.newID("reservation", "")
	r, err := st.add("reservation", "", id, mlvArn("reservation:"+id), doc, tags)
	if err != nil {
		return nil, err
	}
	st.remember(req.op, rjdStr(in, "requestId"), r)
	return map[string]any{"reservation": shapeMlvReservation(r)}, nil
}

func (s *Server) mlvListReservations(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("reservation", "") {
		if out := shapeMlvReservation(r); mlvSpecMatches(req.in, out) {
			items = append(items, out)
		}
	}
	return mlvPage(req.in, items, "reservations")
}

func (s *Server) mlvDescribeReservation(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.get("reservation", "", rjdStr(req.in, "ReservationId"))
	if err != nil {
		return nil, err
	}
	return shapeMlvReservation(r), nil
}

func (s *Server) mlvUpdateReservation(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("reservation", "", rjdStr(req.in, "ReservationId"))
	if err != nil {
		return nil, err
	}
	doc := mlvMerge(r.doc, req.in, "name")
	if rs := rjdMap(req.in, "renewalSettings"); rs != nil {
		doc["renewalSettings"] = mlvMerge(rjdMap(r.doc, "renewalSettings"), rs, "automaticRenewal", "renewalCount")
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return map[string]any{"reservation": shapeMlvReservation(r)}, nil
}

func (s *Server) mlvDeleteReservation(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("reservation", "", rjdStr(req.in, "ReservationId"))
	if err != nil {
		return nil, err
	}
	if shapeMlvReservation(r)["state"] == "ACTIVE" {
		return nil, mlvConflict("reservation %s is ACTIVE; only expired reservations can be deleted", r.id)
	}
	r.set("state", "DELETED")
	return shapeMlvReservation(r), nil
}

// Account configuration and engine versions.

func (s *Server) mlvDescribeAccount(_ mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	return map[string]any{"accountConfiguration": st.account}, nil
}

func (s *Server) mlvUpdateAccount(req mlvRequest) (map[string]any, *mlvErr) {
	conf := rjdMap(req.in, "accountConfiguration")
	if key := rjdStr(conf, "kmsKeyId"); key != "" {
		k, err := s.kms.DescribeKey(key)
		if err != nil || !k.Enabled {
			return nil, mlvBad("KMS key %s does not exist or is not enabled", key)
		}
	}
	st := s.mediaLive
	defer st.lock()()
	st.account = mlvPick(conf, "kmsKeyId") // replaced, never mutated
	return map[string]any{"accountConfiguration": st.account}, nil
}

func (s *Server) mlvListVersions(_ mlvRequest) (map[string]any, *mlvErr) {
	return map[string]any{"versions": mlvVersions}, nil
}
