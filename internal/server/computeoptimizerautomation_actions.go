package server

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/services/ec2"
)

// Recommended actions and automation events. Actions are derived from the
// EC2 store's EBS volumes on every read, so they follow EC2 exactly:
//
//   - an unattached volume: SnapshotAndDeleteUnattachedEbsVolume, saving its
//     storage cost less the cost of keeping a snapshot;
//   - a gp2 volume: UpgradeEbsVolumeType to gp3 (same size, gp3 baseline
//     3,000 IOPS / 125 MiB/s), saving the price difference.
//
// Action IDs hash the volume ID and action type, so they're stable. Starting
// an event applies the action to EC2 (snapshot + delete, or modify) and the
// event then moves Ready -> InProgress -> Complete; rolling back recreates
// the volume from the snapshot, or restores the old volume type, and moves
// RollbackReady -> RollbackInProgress -> RollbackComplete.

const (
	coaLookBackDays    = 14
	coaSnapshotPerGiB  = 0.05 // USD per GiB-month of snapshot storage
	coaVolumeEventName = "Compute Optimizer Automation"
)

// USD per GiB-month, us-east-1.
var coaVolumePrice = map[string]float64{
	"gp2": 0.10, "gp3": 0.08, "io1": 0.125, "io2": 0.125, "st1": 0.045, "sc1": 0.015, "standard": 0.05,
}

type coaAction struct {
	id, actionType, volumeID, volumeType, az string
	size, iops, throughput                   int
	tags                                     map[string]string
	savings                                  float64
}

func coaSavings(v float64) map[string]any {
	v = math.Round(v*100) / 100
	return map[string]any{"currency": "USD", "beforeDiscountSavings": v, "afterDiscountSavings": v, "savingsEstimationMode": "BeforeDiscount"}
}

func coaActionID(volumeID, actionType string) string {
	sum := sha256.Sum256([]byte(volumeID + "/" + actionType))
	return hex.EncodeToString(sum[:8])
}

// coaActions derives the current recommended actions from EC2 (no COA lock).
func (s *Server) coaActions() []*coaAction {
	var out []*coaAction
	for _, v := range s.ec2.DescribeVolumes(nil) {
		base := coaAction{
			volumeID: v.ID, volumeType: v.VolumeType, az: v.AvailabilityZone,
			size: int(v.SizeGiB), iops: int(v.Iops), throughput: int(v.Throughput), tags: v.Tags,
		}
		price := coaVolumePrice[v.VolumeType] * float64(v.SizeGiB)
		if v.State == "available" && len(v.Attachments) == 0 && price > coaSnapshotPerGiB*float64(v.SizeGiB) {
			a := base
			a.actionType, a.savings = "SnapshotAndDeleteUnattachedEbsVolume", price-coaSnapshotPerGiB*float64(v.SizeGiB)
			out = append(out, &a)
		}
		if v.VolumeType == "gp2" {
			a := base
			a.actionType, a.savings = "UpgradeEbsVolumeType", (coaVolumePrice["gp2"]-coaVolumePrice["gp3"])*float64(v.SizeGiB)
			out = append(out, &a)
		}
	}
	for _, a := range out {
		a.id = coaActionID(a.volumeID, a.actionType)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (a *coaAction) arn() string {
	return "arn:aws:ec2:" + coaRegion + ":" + coaAccount + ":volume/" + a.volumeID
}

func (a *coaAction) payload() map[string]any {
	current := map[string]any{"type": a.volumeType, "sizeInGib": float64(a.size), "iops": float64(a.iops), "throughput": float64(a.throughput)}
	out := map[string]any{
		"recommendedActionId": a.id, "resourceArn": a.arn(), "resourceId": a.volumeID, "accountId": coaAccount,
		"region": coaRegion, "resourceType": "EbsVolume", "lookBackPeriodInDays": float64(coaLookBackDays),
		"recommendedActionType": a.actionType, "restartNeeded": false, "estimatedMonthlySavings": coaSavings(a.savings),
		"currentResourceDetails":     map[string]any{"ebsVolume": map[string]any{"configuration": current}},
		"currentResourceSummary":     strconv.Itoa(a.size) + " GiB " + a.volumeType,
		"resourceTags":               coaTagList(a.tags),
		"recommendedResourceSummary": "Snapshot and delete the volume",
	}
	if a.actionType == "UpgradeEbsVolumeType" {
		out["recommendedResourceSummary"] = strconv.Itoa(a.size) + " GiB gp3"
		out["recommendedResourceDetails"] = map[string]any{"ebsVolume": map[string]any{"configuration": map[string]any{
			"type": "gp3", "sizeInGib": float64(a.size), "iops": float64(3000), "throughput": float64(125),
		}}}
	}
	return out
}

// attribute returns an action's value for a rule criterion.
func (a *coaAction) attribute(name, tagKey string) (string, bool) {
	switch name {
	case "region":
		return coaRegion, true
	case "resourceArn":
		return a.arn(), true
	case "ebsVolumeType":
		return a.volumeType, true
	case "ebsVolumeSizeInGib":
		return strconv.Itoa(a.size), true
	case "estimatedMonthlySavings":
		return strconv.FormatFloat(math.Round(a.savings*100)/100, 'f', -1, 64), true
	case "lookBackPeriodInDays":
		return strconv.Itoa(coaLookBackDays), true
	case "restartNeeded":
		return "false", true
	case "resourceTag":
		v, ok := a.tags[tagKey]
		return v, ok
	}
	return "", false
}

func (a *coaAction) filterValues(name string) []string {
	switch name {
	case "ResourceType":
		return []string{"EbsVolume"}
	case "RecommendedActionType":
		return []string{a.actionType}
	case "ResourceId":
		return []string{a.volumeID}
	case "LookBackPeriodInDays":
		return []string{strconv.Itoa(coaLookBackDays)}
	case "CurrentResourceDetailsEbsVolumeType":
		return []string{a.volumeType}
	case "AccountId":
		return []string{coaAccount}
	case "RestartNeeded":
		return []string{"false"}
	}
	var out []string
	for k, v := range a.tags {
		if name == "ResourceTagsKey" {
			out = append(out, k)
		} else if name == "ResourceTagsValue" {
			out = append(out, v)
		}
	}
	return out
}

// coaInOrganizationalUnits: this account's resources sit under the
// organization root, so only a root ID (r-...) selects them.
func coaInOrganizationalUnits(ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	for _, id := range ids {
		if strings.HasPrefix(id, "r-") {
			return true
		}
	}
	return false
}

func (s *Server) coaFilteredActions(in map[string]any) []*coaAction {
	if !coaInOrganizationalUnits(cborStrings(in, "organizationalUnitIds")) {
		return nil
	}
	var out []*coaAction
	for _, a := range s.coaActions() {
		if coaFiltersMatch(cborList(in, "filters"), a.filterValues) {
			out = append(out, a)
		}
	}
	return out
}

func coaActionPage(in map[string]any, actions []*coaAction, key string) (map[string]any, *cborErr) {
	start, end, next, err := cborPage(cborStr(in, "nextToken"), len(actions), cborNum(in, "maxResults", 100), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, a := range actions[start:end] {
		items = append(items, a.payload())
	}
	return map[string]any{key: items, "nextToken": next}, nil
}

func (s *Server) coaListActions(req cborRequest) (map[string]any, *cborErr) {
	return coaActionPage(req.in, s.coaFilteredActions(req.in), "recommendedActions")
}

// coaSummaries totals actions per recommended action type.
func coaSummaries(in map[string]any, actions []*coaAction, key string) (map[string]any, *cborErr) {
	count, total := map[string]int{}, map[string]float64{}
	for _, a := range actions {
		count[a.actionType]++
		total[a.actionType] += math.Round(a.savings*100) / 100
	}
	keys := make([]string, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	start, end, next, err := cborPage(cborStr(in, "nextToken"), len(keys), cborNum(in, "maxResults", 100), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, k := range keys[start:end] {
		items = append(items, map[string]any{"key": k, "total": map[string]any{
			"recommendedActionCount": float64(count[k]), "estimatedMonthlySavings": coaSavings(total[k]),
		}})
	}
	return map[string]any{key: items, "nextToken": next}, nil
}

func (s *Server) coaListActionSummaries(req cborRequest) (map[string]any, *cborErr) {
	return coaSummaries(req.in, s.coaFilteredActions(req.in), "recommendedActionSummaries")
}

// coaPreview selects the actions a rule with this input would act on.
func (s *Server) coaPreview(in map[string]any) ([]*coaAction, *cborErr) {
	criteria := cborObj(in, "criteria")
	if err := coaCheckCriteria(criteria); err != nil {
		return nil, err
	}
	scope := cborObj(in, "organizationScope")
	if ids := cborStrings(scope, "accountIds"); len(ids) > 0 && !slices.Contains(ids, coaAccount) {
		return nil, nil
	}
	if slices.Contains(cborStrings(scope, "excludedAccountIds"), coaAccount) || !coaInOrganizationalUnits(cborStrings(scope, "organizationalUnitIds")) {
		return nil, nil
	}
	types := cborStrings(in, "recommendedActionTypes")
	var out []*coaAction
	for _, a := range s.coaActions() {
		if slices.Contains(types, a.actionType) && coaMatches(criteria, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *Server) coaRulePreview(req cborRequest) (map[string]any, *cborErr) {
	actions, err := s.coaPreview(req.in)
	if err != nil {
		return nil, err
	}
	return coaActionPage(req.in, actions, "previewResults")
}

func (s *Server) coaRulePreviewSummaries(req cborRequest) (map[string]any, *cborErr) {
	actions, err := s.coaPreview(req.in)
	if err != nil {
		return nil, err
	}
	return coaSummaries(req.in, actions, "previewResultSummaries")
}

// ---- automation events ----

type coaPhase struct {
	status string
	at     time.Time
}

type coaEventStep struct {
	id, stepType, resourceID string
	rollback                 bool
	started                  time.Time
}

type coaEvent struct {
	id, actionID, actionType, volumeID, ruleID string
	savings                                    float64
	status, reason                             string
	phases                                     []coaPhase
	steps                                      []coaEventStep
	created, completed                         time.Time
	// what rollback needs
	snapshotID, volumeType, az string
	size, iops, throughput     int
	tags                       map[string]string
}

var coaTerminal = map[string]bool{"Complete": true, "Failed": true, "Cancelled": true, "RollbackComplete": true, "RollbackFailed": true}

func (st *coaStore) settleLocked() {
	now := st.now()
	for _, e := range st.events {
		for len(e.phases) > 0 && !now.Before(e.phases[0].at) {
			e.status = e.phases[0].status
			e.phases = e.phases[1:]
			if coaTerminal[e.status] {
				e.completed = now
			}
		}
	}
}

func (st *coaStore) scheduleLocked(e *coaEvent, statuses ...string) {
	e.phases = nil
	at := st.now()
	for _, status := range statuses {
		at = at.Add(st.step)
		e.phases = append(e.phases, coaPhase{status: status, at: at})
	}
}

func (st *coaStore) eventLocked(id string) (*coaEvent, *cborErr) {
	st.settleLocked()
	e := st.events[id]
	if e == nil {
		return nil, coaNotFound("automation event %s was not found", id)
	}
	return e, nil
}

func (e *coaEvent) payload() map[string]any {
	out := map[string]any{
		"eventId": e.id, "eventType": e.actionType, "eventStatus": e.status, "resourceId": e.volumeID,
		"resourceArn": "arn:aws:ec2:" + coaRegion + ":" + coaAccount + ":volume/" + e.volumeID, "recommendedActionId": e.actionID,
		"accountId": coaAccount, "region": coaRegion, "resourceType": "EbsVolume", "createdTimestamp": cborEpoch(e.created),
		"estimatedMonthlySavings": coaSavings(e.savings), "eventDescription": coaVolumeEventName + ": " + e.actionType + " on " + e.volumeID,
	}
	if e.ruleID != "" {
		out["ruleId"] = e.ruleID
	}
	if e.reason != "" {
		out["eventStatusReason"] = e.reason
	}
	if !e.completed.IsZero() {
		out["completedTimestamp"] = cborEpoch(e.completed)
	}
	return out
}

// stepStatus derives a step's status from its event's.
func (e *coaEvent) stepStatus(rollback bool) string {
	if !rollback {
		switch e.status {
		case "Ready", "InProgress", "Failed":
			return e.status
		}
		return "Complete"
	}
	return map[string]string{"RollbackReady": "Ready", "RollbackInProgress": "InProgress", "RollbackComplete": "Complete", "RollbackFailed": "Failed"}[e.status]
}

func (s *Server) coaGetEvent(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.eventLocked(cborStr(req.in, "eventId"))
	if err != nil {
		return nil, err
	}
	return e.payload(), nil
}

func (s *Server) coaListEventSteps(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.eventLocked(cborStr(req.in, "eventId"))
	if err != nil {
		return nil, err
	}
	start, end, next, perr := cborPage(cborStr(req.in, "nextToken"), len(e.steps), cborNum(req.in, "maxResults", 100), coaInvalid)
	if perr != nil {
		return nil, perr
	}
	items := make([]any, 0, end-start)
	for _, step := range e.steps[start:end] {
		item := map[string]any{
			"eventId": e.id, "stepId": step.id, "stepType": step.stepType, "stepStatus": e.stepStatus(step.rollback),
			"resourceId": step.resourceID, "startTimestamp": cborEpoch(step.started), "estimatedMonthlySavings": coaSavings(0),
		}
		if !step.rollback && step.stepType != "CreateEbsSnapshot" {
			item["estimatedMonthlySavings"] = coaSavings(e.savings)
		}
		if item["stepStatus"] == "Complete" && !e.completed.IsZero() {
			item["completedTimestamp"] = cborEpoch(e.completed)
		}
		items = append(items, item)
	}
	return map[string]any{"automationEventSteps": items, "nextToken": next}, nil
}

func (e *coaEvent) filterValues(name string) []string {
	switch name {
	case "AccountId":
		return []string{coaAccount}
	case "ResourceType":
		return []string{"EbsVolume"}
	case "EventType":
		return []string{e.actionType}
	case "EventStatus":
		return []string{e.status}
	}
	return nil
}

// coaTimeIn reads an optional timestamp member (epoch seconds or RFC 3339).
func coaTimeIn(in map[string]any, key string) (time.Time, bool) {
	switch v := in[key].(type) {
	case float64:
		return time.UnixMilli(int64(math.Round(v * 1000))).UTC(), true
	case string:
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// coaEventsLocked lists events matching filters and a creation-time window.
func (st *coaStore) eventsLocked(in map[string]any, from, to time.Time) []*coaEvent {
	st.settleLocked()
	if !coaInOrganizationalUnits(cborStrings(in, "organizationalUnitIds")) {
		return nil
	}
	var out []*coaEvent
	for _, id := range st.eventOrder {
		e := st.events[id]
		if (!from.IsZero() && e.created.Before(from)) || (!to.IsZero() && !e.created.Before(to)) {
			continue
		}
		if coaFiltersMatch(cborList(in, "filters"), e.filterValues) {
			out = append(out, e)
		}
	}
	return out
}

func (s *Server) coaListEvents(req cborRequest) (map[string]any, *cborErr) {
	from, _ := coaTimeIn(req.in, "startTimeInclusive")
	to, _ := coaTimeIn(req.in, "endTimeExclusive")
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	events := st.eventsLocked(req.in, from, to)
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(events), cborNum(req.in, "maxResults", 100), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, e := range events[start:end] {
		items = append(items, e.payload())
	}
	return map[string]any{"automationEvents": items, "nextToken": next}, nil
}

// coaListEventSummaries totals events per UTC day and event status.
func (s *Server) coaListEventSummaries(req cborRequest) (map[string]any, *cborErr) {
	var from, to time.Time
	for key, dst := range map[string]*time.Time{"startDateInclusive": &from, "endDateExclusive": &to} {
		if v := cborStr(req.in, key); v != "" {
			t, err := time.Parse("2006-01-02", v)
			if err != nil {
				return nil, coaInvalid(key + " must be a date in YYYY-MM-DD form")
			}
			*dst = t
		}
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	defer st.mu.Unlock()
	type bucket struct {
		day, status string
		count       int
		savings     float64
	}
	buckets := map[string]*bucket{}
	for _, e := range st.eventsLocked(req.in, from, to) {
		day := e.created.UTC().Format("2006-01-02")
		k := day + "|" + e.status
		if buckets[k] == nil {
			buckets[k] = &bucket{day: day, status: e.status}
		}
		buckets[k].count++
		buckets[k].savings += math.Round(e.savings*100) / 100
	}
	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	start, end, next, err := cborPage(cborStr(req.in, "nextToken"), len(keys), cborNum(req.in, "maxResults", 100), coaInvalid)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, end-start)
	for _, k := range keys[start:end] {
		b := buckets[k]
		day, _ := time.Parse("2006-01-02", b.day)
		items = append(items, map[string]any{
			"key":        b.day,
			"dimensions": []any{map[string]any{"key": "EventStatus", "value": b.status}},
			"timePeriod": map[string]any{"startTimeInclusive": cborEpoch(day), "endTimeExclusive": cborEpoch(day.AddDate(0, 0, 1))},
			"total":      map[string]any{"automationEventCount": float64(b.count), "estimatedMonthlySavings": coaSavings(b.savings)},
		})
	}
	return map[string]any{"automationEventSummaries": items, "nextToken": next}, nil
}

// addEventLocked stores a new event, forgetting the oldest finished ones past
// the cap.
func (st *coaStore) addEventLocked(e *coaEvent) *cborErr {
	for len(st.eventOrder) >= coaMaxEvents {
		dropped := false
		for i, id := range st.eventOrder {
			if coaTerminal[st.events[id].status] {
				delete(st.events, id)
				st.eventOrder = append(st.eventOrder[:i:i], st.eventOrder[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			return cborErrorf(http.StatusPaymentRequired, "ServiceQuotaExceededException", "too many automation events in progress")
		}
	}
	st.events[e.id] = e
	st.eventOrder = append(st.eventOrder, e.id)
	return nil
}

func (s *Server) coaStartEvent(req cborRequest) (map[string]any, *cborErr) {
	actionID := cborStr(req.in, "recommendedActionId")
	var action *coaAction
	for _, a := range s.coaActions() {
		if a.id == actionID {
			action = a
		}
	}
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	st.settleLocked()
	token := cborStr(req.in, "clientToken")
	if id, hit, mismatch := st.tokens.lookup("StartAutomationEvent", token, req.in); mismatch {
		st.mu.Unlock()
		return nil, coaMismatch()
	} else if e := st.events[id]; hit && e != nil {
		st.mu.Unlock()
		return map[string]any{"recommendedActionId": e.actionID, "eventId": e.id, "eventStatus": e.status}, nil
	}
	if action == nil {
		st.mu.Unlock()
		return nil, coaNotFound("recommended action %s was not found", actionID)
	}
	for _, e := range st.events {
		if e.volumeID == action.volumeID && !coaTerminal[e.status] {
			st.mu.Unlock()
			return nil, coaInvalid("automation event " + e.id + " is already acting on " + action.volumeID)
		}
	}
	now := st.now()
	e := &coaEvent{
		id: strings.ToUpper(cborRandomID(16)), actionID: action.id, actionType: action.actionType, volumeID: action.volumeID,
		savings: action.savings, status: "Ready", created: now, volumeType: action.volumeType, az: action.az,
		size: action.size, iops: action.iops, throughput: action.throughput, tags: action.tags,
	}
	if err := st.addEventLocked(e); err != nil {
		st.mu.Unlock()
		return nil, err
	}
	st.tokens.remember("StartAutomationEvent", token, req.in, e.id)
	st.mu.Unlock()

	// Apply the action to EC2 with the COA lock released.
	var steps []coaEventStep
	var snapshotID string
	var failure error
	if action.actionType == "SnapshotAndDeleteUnattachedEbsVolume" {
		snap, err := s.ec2.CreateSnapshot(action.volumeID, coaVolumeEventName+" event "+e.id, nil)
		if failure = err; err == nil {
			snapshotID = snap.ID
			steps = append(steps, coaEventStep{id: cborRandomID(16), stepType: "CreateEbsSnapshot", resourceID: snap.ID, started: now})
			failure = s.ec2.DeleteVolume(action.volumeID)
			steps = append(steps, coaEventStep{id: cborRandomID(16), stepType: "DeleteEbsVolume", resourceID: action.volumeID, started: now})
		}
	} else {
		gp3, iops, throughput := "gp3", int32(3000), int32(125)
		_, failure = s.ec2.ModifyVolume(action.volumeID, nil, &iops, &throughput, &gp3, nil)
		steps = append(steps, coaEventStep{id: cborRandomID(16), stepType: "ModifyEbsVolume", resourceID: action.volumeID, started: now})
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	e.steps, e.snapshotID = steps, snapshotID
	if failure != nil {
		e.status, e.reason, e.completed = "Failed", "EC2 refused the change: "+failure.Error(), st.now()
	} else {
		st.scheduleLocked(e, "InProgress", "Complete")
	}
	return map[string]any{"recommendedActionId": action.id, "eventId": e.id, "eventStatus": "Ready"}, nil
}

func (s *Server) coaRollbackEvent(req cborRequest) (map[string]any, *cborErr) {
	st := s.computeOptimizerAutomation
	st.mu.Lock()
	token := cborStr(req.in, "clientToken")
	if _, hit, mismatch := st.tokens.lookup("RollbackAutomationEvent", token, req.in); mismatch {
		st.mu.Unlock()
		return nil, coaMismatch()
	} else if hit {
		e, err := st.eventLocked(cborStr(req.in, "eventId"))
		st.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return map[string]any{"eventId": e.id, "eventStatus": e.status}, nil
	}
	e, err := st.eventLocked(cborStr(req.in, "eventId"))
	if err == nil && e.status != "Complete" {
		err = coaInvalid("only Complete automation events can be rolled back; " + e.id + " is " + e.status)
	}
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	e.status, e.phases = "RollbackReady", nil
	st.tokens.remember("RollbackAutomationEvent", token, req.in, e.id)
	snapshotID, volumeID, actionType := e.snapshotID, e.volumeID, e.actionType
	volumeType, az, size, iops, throughput := e.volumeType, e.az, e.size, e.iops, e.throughput
	tags := make([]ec2.Tag, 0, len(e.tags))
	for k, v := range e.tags {
		tags = append(tags, ec2.Tag{Key: k, Value: v})
	}
	now := st.now()
	st.mu.Unlock()

	var step coaEventStep
	var failure error
	if actionType == "SnapshotAndDeleteUnattachedEbsVolume" {
		vol, err := s.ec2.CreateVolume(int32(size), az, volumeType, snapshotID, tags)
		failure = err
		step = coaEventStep{id: cborRandomID(16), stepType: "CreateEbsVolume", resourceID: vol.ID, rollback: true, started: now}
	} else {
		var iopsP, throughputP *int32
		if iops > 0 {
			n := int32(iops)
			iopsP = &n
		}
		if throughput > 0 {
			n := int32(throughput)
			throughputP = &n
		}
		_, failure = s.ec2.ModifyVolume(volumeID, nil, iopsP, throughputP, &volumeType, nil)
		step = coaEventStep{id: cborRandomID(16), stepType: "ModifyEbsVolume", resourceID: volumeID, rollback: true, started: now}
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	e.steps = append(append([]coaEventStep(nil), e.steps...), step)
	if failure != nil {
		e.status, e.reason, e.completed = "RollbackFailed", "EC2 refused the rollback: "+failure.Error(), st.now()
	} else {
		e.completed = time.Time{}
		st.scheduleLocked(e, "RollbackInProgress", "RollbackComplete")
	}
	return map[string]any{"eventId": e.id, "eventStatus": "RollbackReady"}, nil
}
