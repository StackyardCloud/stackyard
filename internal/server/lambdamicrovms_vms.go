package server

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Lambda MicroVMs: running microVMs, their auth/shell tokens, and tags.

type lmvmMicrovm struct {
	id, imageArn, version, role, kms, token, reason string
	idle                                            any
	maxDuration                                     int
	ingress, egress                                 []string
	state                                           string
	stateDue                                        time.Time // when a transitional state completes
	started, active, suspended, terminated          time.Time
}

func lmvmEndpoint(id string) string {
	return fmt.Sprintf("https://%s.microvm.lambda.%s.on.aws", id, lcoreRegion)
}

// settleMicrovmsLocked applies due transitions, the idle policy and the
// maximum duration, and drops the oldest terminated microVMs over the cap.
func (st *lmvmStore) settleMicrovmsLocked(now time.Time) {
	for _, vm := range st.microvms {
		if (vm.state == "PENDING" || vm.state == "SUSPENDING" || vm.state == "TERMINATING") && !now.Before(vm.stateDue) {
			switch vm.state {
			case "PENDING":
				vm.state, vm.active = "RUNNING", vm.stateDue
			case "SUSPENDING":
				vm.state, vm.suspended = "SUSPENDED", vm.stateDue
			case "TERMINATING":
				vm.state, vm.terminated = "TERMINATED", vm.stateDue
			}
		}
		if vm.state == "TERMINATED" {
			continue
		}
		if end := vm.started.Add(time.Duration(vm.maxDuration) * time.Second); !now.Before(end) {
			vm.state, vm.terminated, vm.reason = "TERMINATED", end, "MaximumDurationReached"
			continue
		}
		idle, _ := vm.idle.(map[string]any)
		if idle == nil {
			continue
		}
		maxIdle, _ := lcoreInt(idle, "maxIdleDurationSeconds")
		suspendFor, _ := lcoreInt(idle, "suspendedDurationSeconds")
		if at := vm.active.Add(time.Duration(maxIdle) * time.Second); vm.state == "RUNNING" && !now.Before(at) {
			vm.state, vm.suspended, vm.reason = "SUSPENDED", at, "IdleTimeout"
		}
		if at := vm.suspended.Add(time.Duration(suspendFor) * time.Second); vm.state == "SUSPENDED" && suspendFor > 0 && !now.Before(at) {
			vm.state, vm.terminated, vm.reason = "TERMINATED", at, "SuspendedDurationReached"
		}
	}
	for len(st.order) > lmvmMaxStoredVMs {
		drop := -1
		for i, id := range st.order {
			if st.microvms[id].state == "TERMINATED" {
				drop = i
				break
			}
		}
		if drop < 0 {
			break
		}
		delete(st.microvms, st.order[drop])
		st.order = append(append([]string{}, st.order[:drop]...), st.order[drop+1:]...)
	}
}

func (vm *lmvmMicrovm) out() map[string]any {
	out := map[string]any{
		"microvmId": vm.id, "state": vm.state, "endpoint": lmvmEndpoint(vm.id), "imageArn": vm.imageArn,
		"imageVersion": vm.version, "maximumDurationInSeconds": float64(vm.maxDuration), "startedAt": c9Epoch(vm.started),
		"ingressNetworkConnectors": c9AnyStrings(vm.ingress), "egressNetworkConnectors": c9AnyStrings(vm.egress),
	}
	if vm.role != "" {
		out["executionRoleArn"] = vm.role
	}
	if vm.kms != "" {
		out["kmsKeyIdentifier"] = vm.kms
	}
	if vm.idle != nil {
		out["idlePolicy"] = vm.idle
	}
	if vm.reason != "" {
		out["stateReason"] = vm.reason
	}
	if !vm.terminated.IsZero() {
		out["terminatedAt"] = c9Epoch(vm.terminated)
	}
	return out
}

func (st *lmvmStore) microvmLocked(id string) (*lmvmMicrovm, *lcoreErr) {
	if vm := st.microvms[id]; vm != nil {
		return vm, nil
	}
	return nil, lmvmNotFound("Microvm", id)
}

func (s *Server) lmvmRun(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	ingress, egress := lcoreStrings(lcoreList(in, "ingressNetworkConnectors")), lcoreStrings(lcoreList(in, "egressNetworkConnectors"))
	// Lambda Core is consulted before this store's lock is taken.
	for _, ref := range append(append([]string{}, ingress...), egress...) {
		if _, e := s.lcore.usable(ref, "MicroVm"); e != nil {
			return nil, lmvmFrom(e)
		}
	}
	maxDuration, ok := lcoreInt(in, "maximumDurationInSeconds")
	if !ok {
		maxDuration = lmvmDefaultDuration
	}
	ref, version, token := lcoreStr(in, "imageIdentifier"), lcoreStr(in, "imageVersion"), lcoreStr(in, "clientToken")
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	if token != "" {
		for _, vm := range st.microvms {
			if vm.token == token {
				return vm.out(), nil
			}
		}
	}
	imageArn, resolved, status, managed := lmvmManagedVersion(ref, version)
	switch {
	case managed && resolved == "":
		return nil, lmvmNotFound("MicrovmImageVersion", version)
	case managed && status != "AVAILABLE":
		return nil, lmvmValidation("managed image version %s is %s", resolved, status)
	case !managed:
		img, e := st.liveImageLocked(ref)
		if e != nil {
			return nil, e
		}
		v := img.latestActive(now)
		if version != "" {
			v = img.version(version)
			if v == nil {
				return nil, lmvmNotFound("MicrovmImageVersion", version)
			}
		}
		if v == nil || v.state(now) != "SUCCESSFUL" || v.status != "ACTIVE" {
			return nil, lmvmConflict("MicrovmImage", img.name, "image %s has no built, active version to run", img.name)
		}
		imageArn, resolved = lmvmImageArn(img.name), v.version
	}
	live := 0
	for _, vm := range st.microvms {
		if vm.state != "TERMINATED" {
			live++
		}
	}
	if live >= lmvmMaxLiveMicrovms {
		return nil, lmvmQuota("Microvm", "an account may run at most %d microVMs", lmvmMaxLiveMicrovms)
	}
	vm := &lmvmMicrovm{
		id: "mvm-" + randomHex(9), imageArn: imageArn, version: resolved, role: lcoreStr(in, "executionRoleArn"),
		kms: lcoreStr(in, "kmsKeyIdentifier"), token: token, idle: in["idlePolicy"],
		maxDuration: maxDuration, ingress: ingress, egress: egress, state: "PENDING", stateDue: now.Add(st.delay),
		started: now, active: now,
	}
	st.microvms[vm.id] = vm
	st.order = append(st.order, vm.id)
	return vm.out(), nil
}

func (s *Server) lmvmGetMicrovm(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	vm, e := st.microvmLocked(lcoreStr(in, "microvmIdentifier"))
	if e != nil {
		return nil, e
	}
	return vm.out(), nil
}

func (s *Server) lmvmListMicrovms(in map[string]any) (map[string]any, *lcoreErr) {
	st := s.lmvm
	limit, _ := lcoreInt(in, "maxResults")
	image, version := lcoreStr(in, "imageIdentifier"), lcoreStr(in, "imageVersion")
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	items := []any{}
	for i := len(st.order) - 1; i >= 0; i-- {
		vm := st.microvms[st.order[i]]
		if image != "" && image != vm.imageArn && !strings.HasSuffix(vm.imageArn, ":microvm-image:"+image) {
			continue
		}
		if version != "" && version != vm.version {
			continue
		}
		items = append(items, map[string]any{
			"microvmId": vm.id, "state": vm.state, "imageArn": vm.imageArn, "imageVersion": vm.version, "startedAt": c9Epoch(vm.started),
		})
	}
	return lmvmPage(in, items, limit)
}

// lmvmTransition moves a microVM from one of from to state "via" (or
// straight to "to" when via is "").
func (s *Server) lmvmTransition(in map[string]any, from []string, via string) (map[string]any, *lcoreErr) {
	st := s.lmvm
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	vm, e := st.microvmLocked(lcoreStr(in, "microvmIdentifier"))
	if e != nil {
		return nil, e
	}
	if !containsString(from, vm.state) {
		return nil, lmvmConflict("Microvm", vm.id, "microVM %s is %s", vm.id, vm.state)
	}
	vm.state, vm.stateDue, vm.reason = via, now.Add(st.delay), ""
	return map[string]any{}, nil
}

func (s *Server) lmvmSuspend(in map[string]any) (map[string]any, *lcoreErr) {
	return s.lmvmTransition(in, []string{"RUNNING"}, "SUSPENDING")
}

func (s *Server) lmvmResume(in map[string]any) (map[string]any, *lcoreErr) {
	return s.lmvmTransition(in, []string{"SUSPENDED"}, "PENDING")
}

func (s *Server) lmvmTerminate(in map[string]any) (map[string]any, *lcoreErr) {
	return s.lmvmTransition(in, []string{"PENDING", "RUNNING", "SUSPENDING", "SUSPENDED"}, "TERMINATING")
}

// lmvmPorts checks allowedPorts and renders them as "80,8000-8080" or "all".
func lmvmPorts(specs []any) (string, *lcoreErr) {
	if len(specs) == 0 || len(specs) > lmvmMaxPortSpecs {
		return "", lmvmValidation("allowedPorts takes between 1 and %d entries", lmvmMaxPortSpecs)
	}
	parts := make([]string, 0, len(specs))
	for _, item := range specs {
		spec, _ := item.(map[string]any)
		port, hasPort := lcoreInt(spec, "port")
		rng := lcoreObj(spec, "range")
		_, all := spec["allPorts"]
		set := 0
		for _, b := range []bool{hasPort, rng != nil, all} {
			if b {
				set++
			}
		}
		if set != 1 {
			return "", lmvmValidation("each allowedPorts entry sets exactly one of port, range and allPorts")
		}
		switch {
		case hasPort:
			parts = append(parts, strconv.Itoa(port))
		case rng != nil:
			start, _ := lcoreInt(rng, "startPort")
			end, _ := lcoreInt(rng, "endPort")
			if start > end {
				return "", lmvmValidation("range startPort %d is after endPort %d", start, end)
			}
			parts = append(parts, fmt.Sprintf("%d-%d", start, end))
		default:
			parts = append(parts, "all")
		}
	}
	return strings.Join(parts, ","), nil
}

// lmvmIssueToken hands out a random token for a running microVM. A suspended
// microVM whose idle policy enables auto-resume is resumed. Tokens are not
// stored and are never returned by any other operation.
func (s *Server) lmvmIssueToken(in map[string]any, kind, ports string) (map[string]any, *lcoreErr) {
	minutes, _ := lcoreInt(in, "expirationInMinutes")
	if minutes < 1 || minutes > lmvmMaxTokenMinutes {
		return nil, lmvmValidation("expirationInMinutes must be between 1 and %d", lmvmMaxTokenMinutes)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, &lcoreErr{status: 500, code: "InternalServerException", msg: "could not generate a token"}
	}
	st := s.lmvm
	now := time.Now().UTC()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(now)
	vm, e := st.microvmLocked(lcoreStr(in, "microvmIdentifier"))
	if e != nil {
		return nil, e
	}
	idle, _ := vm.idle.(map[string]any)
	if resume, _ := idle["autoResumeEnabled"].(bool); vm.state == "SUSPENDED" && resume {
		vm.state, vm.stateDue, vm.reason = "PENDING", now.Add(st.delay), ""
	}
	if vm.state != "RUNNING" && vm.state != "PENDING" {
		return nil, lmvmConflict("Microvm", vm.id, "microVM %s is %s", vm.id, vm.state)
	}
	vm.active = now
	token := map[string]any{
		"token": base64.RawURLEncoding.EncodeToString(raw), "tokenType": kind,
		"expiresAt": now.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339), "endpoint": lmvmEndpoint(vm.id),
	}
	if ports != "" {
		token["allowedPorts"] = ports
	}
	return map[string]any{"authToken": token}, nil
}

func (s *Server) lmvmCreateAuthToken(in map[string]any) (map[string]any, *lcoreErr) {
	ports, e := lmvmPorts(lcoreList(in, "allowedPorts"))
	if e != nil {
		return nil, e
	}
	return s.lmvmIssueToken(in, "Bearer", ports)
}

func (s *Server) lmvmCreateShellToken(in map[string]any) (map[string]any, *lcoreErr) {
	return s.lmvmIssueToken(in, "Shell", "")
}

// lmvmTags runs fn on the tags of a microvm-image or network-connector ARN.
// Network connectors live in the Lambda Core store; only one lock is held.
func (s *Server) lmvmTags(arn string, fn func(map[string]string) (map[string]string, *lcoreErr)) (map[string]string, *lcoreErr) {
	if lmvmTaggedType("/2017-03-31/tags/"+arn) == "network-connector" {
		tags, e := s.lcore.tagConnector(arn, fn)
		if e != nil {
			return nil, lmvmFrom(e)
		}
		return tags, nil
	}
	st := s.lmvm
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settleLocked(time.Now())
	img, e := st.imageLocked(arn)
	if e != nil {
		return nil, e
	}
	tags, e := fn(img.tags)
	if e != nil {
		return nil, e
	}
	img.tags = tags
	return tags, nil
}

func (s *Server) lmvmTagResource(in map[string]any) (map[string]any, *lcoreErr) {
	add := lcoreObj(in, "Tags")
	_, e := s.lmvmTags(lcoreStr(in, "Resource"), func(cur map[string]string) (map[string]string, *lcoreErr) {
		tags, ok := lcoreMergeTags(cur, add)
		if !ok {
			return nil, lmvmValidation("a resource may have at most %d tags and keys may not start with aws:", lcoreMaxTags)
		}
		return tags, nil
	})
	return nil, e
}

func (s *Server) lmvmUntagResource(in map[string]any) (map[string]any, *lcoreErr) {
	keys := lcoreStrings(lcoreList(in, "TagKeys"))
	_, e := s.lmvmTags(lcoreStr(in, "Resource"), func(cur map[string]string) (map[string]string, *lcoreErr) {
		return lcoreDropTags(cur, keys), nil
	})
	return nil, e
}

func (s *Server) lmvmListTags(in map[string]any) (map[string]any, *lcoreErr) {
	tags, e := s.lmvmTags(lcoreStr(in, "Resource"), func(cur map[string]string) (map[string]string, *lcoreErr) {
		return cur, nil
	})
	if e != nil {
		return nil, e
	}
	return map[string]any{"Tags": lcoreTagsOut(tags)}, nil
}
