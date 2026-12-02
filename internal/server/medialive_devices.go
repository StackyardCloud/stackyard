package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Input devices (Elemental Link): ClaimDevice registers a device ID with the
// account (Stackyard has no hardware, so any well-formed ID can be claimed).
// Settings changes go SYNCING -> SYNCED, reboots DISCONNECTED -> CONNECTED and
// maintenance UPDATING -> UP_TO_DATE. Transfers to this same account show up
// as incoming and can be accepted or rejected.

var mlvDeviceHandlers = map[string]mlvHandler{
	"ClaimDevice": (*Server).mlvClaimDevice, "DescribeInputDevice": (*Server).mlvDescribeDevice,
	"ListInputDevices": (*Server).mlvListDevices, "UpdateInputDevice": (*Server).mlvUpdateDevice,
	"RebootInputDevice": (*Server).mlvRebootDevice, "StartInputDevice": (*Server).mlvStartDevice,
	"StopInputDevice": (*Server).mlvStopDevice, "StartInputDeviceMaintenanceWindow": (*Server).mlvDeviceMaintenance,
	"TransferInputDevice": (*Server).mlvTransferDevice, "ListInputDeviceTransfers": (*Server).mlvListTransfers,
	"AcceptInputDeviceTransfer": (*Server).mlvAcceptTransfer, "RejectInputDeviceTransfer": (*Server).mlvRejectTransfer,
	"CancelInputDeviceTransfer": (*Server).mlvCancelTransfer,
}

var mlvDeviceID = regexp.MustCompile(`^(hd|uhd)-[a-z0-9]{6,32}$`)

var mlvAccountID = regexp.MustCompile(`^[0-9]{12}$`)

// mlvThumbnail is a constant 64x36 JPEG standing in for a device's video.
var mlvThumbnail = sync.OnceValue(func() []byte {
	img := image.NewGray(image.Rect(0, 0, 64, 36))
	for x := 0; x < 64; x++ {
		for y := 0; y < 36; y++ {
			img.SetGray(x, y, color.Gray{Y: uint8(x * 4)})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	return buf.Bytes()
})

func mlvThumbnailB64() string { return base64.StdEncoding.EncodeToString(mlvThumbnail()) }

func mlvDeviceSettingsKey(r *mlvRes) string {
	if rjdStr(r.doc, "type") == "UHD" {
		return "uhdDeviceSettings"
	}
	return "hdDeviceSettings"
}

func (st *mlvStore) shapeDevice(r *mlvRes) map[string]any {
	out := r.shape()
	out["outputType"] = "NONE"
	arns := []string{}
	if user := st.deviceInput(r.id); user != "" {
		out["outputType"] = "MEDIALIVE_INPUT"
		if in, _ := st.get("input", "", user); in != nil {
			arns = append(arns, in.arn)
		}
	} else if rjdStr(rjdMap(rjdMap(r.doc, mlvDeviceSettingsKey(r)), "mediaconnectSettings"), "flowArn") != "" {
		out["outputType"] = "MEDIACONNECT_FLOW"
	}
	out["medialiveInputArns"] = arns
	return out
}

func (s *Server) mlvClaimDevice(req mlvRequest) (map[string]any, *mlvErr) {
	id := rjdStr(req.in, "id")
	if !mlvDeviceID.MatchString(id) {
		return nil, mlvBad("%q is not an input device ID (hd-... or uhd-...)", id)
	}
	st := s.mediaLive
	defer st.lock()()
	if _, err := st.live("device", "", id); err == nil {
		return nil, mlvConflict("input device %s is already claimed", id)
	}
	if old := st.items[mlvKey("device", "", id)]; old != nil {
		st.drop(mlvKey("device", "", id), old)
	}
	sum := sha256.Sum256([]byte(id))
	mac := hex.EncodeToString(sum[:6])
	typ, settings := "HD", map[string]any{"activeInput": "HDMI", "configuredInput": "AUTO", "deviceState": "IDLE",
		"framerate": 29.97, "height": 1080, "width": 1920, "maxBitrate": 10000000, "scanType": "PROGRESSIVE", "latencyMs": 1000}
	if strings.HasPrefix(id, "uhd-") {
		typ = "UHD"
		settings["height"], settings["width"], settings["codec"], settings["maxBitrate"] = 2160, 3840, "HEVC", 40000000
	}
	doc := map[string]any{
		"name": id, "type": typ, "macAddress": strings.Join([]string{mac[0:2], mac[2:4], mac[4:6], mac[6:8], mac[8:10], mac[10:12]}, ":"),
		"serialNumber": strings.ToUpper(hex.EncodeToString(sum[6:12])), "availabilityZone": mlvRegion + "a",
		"networkSettings":                       map[string]any{"dnsAddresses": []any{"10.0.0.2"}, "gateway": "10.0.0.1", "ipAddress": "10.0.0.50", "ipScheme": "DHCP", "subnetMask": "255.255.255.0"},
		strings.ToLower(typ) + "DeviceSettings": settings,
	}
	r, err := st.add("device", "", id, mlvArn("inputDevice:"+id), doc, map[string]string{})
	if err != nil {
		return nil, err
	}
	r.set("connectionState", "CONNECTED")
	r.set("deviceSettingsSyncState", "SYNCED")
	r.set("deviceUpdateStatus", "UP_TO_DATE")
	return map[string]any{}, nil
}

func (s *Server) mlvDescribeDevice(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("device", "", rjdStr(req.in, "InputDeviceId"))
	if err != nil {
		return nil, err
	}
	return st.shapeDevice(r), nil
}

func (s *Server) mlvListDevices(req mlvRequest) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("device", "") {
		items = append(items, st.shapeDevice(r))
	}
	return mlvPage(req.in, items, "inputDevices")
}

func (s *Server) mlvUpdateDevice(req mlvRequest) (map[string]any, *mlvErr) {
	in := req.in
	for _, k := range []string{"hdDeviceSettings", "uhdDeviceSettings"} {
		if flow := rjdStr(rjdMap(rjdMap(in, k), "mediaconnectSettings"), "flowArn"); flow != "" && !s.mediaconnect.mlvHasFlow(flow) {
			return nil, mlvInvalid(k+".mediaconnectSettings.flowArn", "MediaConnect flow %q does not exist", flow)
		}
	}
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("device", "", rjdStr(in, "InputDeviceId"))
	if err != nil {
		return nil, err
	}
	key := mlvDeviceSettingsKey(r)
	other := map[string]string{"hdDeviceSettings": "uhdDeviceSettings", "uhdDeviceSettings": "hdDeviceSettings"}[key]
	if in[other] != nil {
		return nil, mlvBad("input device %s is %s; use %s", r.id, rjdStr(r.doc, "type"), key)
	}
	doc := mlvMerge(r.doc, in, "name", "availabilityZone")
	if conf := rjdMap(in, key); conf != nil {
		if conf["mediaconnectSettings"] != nil && st.deviceInput(r.id) != "" {
			return nil, mlvConflict("input device %s feeds a MediaLive input; it can't also feed a MediaConnect flow", r.id)
		}
		doc[key] = mlvMerge(rjdMap(r.doc, key), conf, "configuredInput", "maxBitrate", "latencyMs", "codec", "mediaconnectSettings", "audioChannelPairs", "inputResolution")
		r.begin("deviceSettingsSyncState", "SYNCING", "SYNCED", time.Now().Add(st.settle))
	}
	if err := st.replace(r, doc); err != nil {
		return nil, err
	}
	return st.shapeDevice(r), nil
}

// mlvDeviceStreaming reports whether a device is sending video.
func mlvDeviceStreaming(r *mlvRes) bool {
	return rjdStr(rjdMap(r.doc, mlvDeviceSettingsKey(r)), "deviceState") == "STREAMING"
}

func (st *mlvStore) setDeviceState(r *mlvRes, state string) *mlvErr {
	key := mlvDeviceSettingsKey(r)
	doc := mlvCopy(r.doc)
	settings := mlvCopy(rjdMap(r.doc, key))
	settings["deviceState"] = state
	doc[key] = settings
	return st.replace(r, doc)
}

// mlvDeviceOp runs fn on a claimed device.
func (s *Server) mlvDeviceOp(req mlvRequest, fn func(*mlvStore, *mlvRes) *mlvErr) (map[string]any, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("device", "", rjdStr(req.in, "InputDeviceId"))
	if err != nil {
		return nil, err
	}
	if err := fn(st, r); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (s *Server) mlvRebootDevice(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvDeviceOp(req, func(st *mlvStore, r *mlvRes) *mlvErr {
		if rjdStr(req.in, "force") != "YES" && (mlvDeviceStreaming(r) || st.deviceInput(r.id) != "") {
			return mlvConflict("input device %s is in use; reboot it with force YES", r.id)
		}
		r.begin("connectionState", "DISCONNECTED", "CONNECTED", time.Now().Add(st.settle))
		return st.setDeviceState(r, "IDLE")
	})
}

func (s *Server) mlvStartDevice(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvDeviceOp(req, func(st *mlvStore, r *mlvRes) *mlvErr {
		if st.shapeDevice(r)["outputType"] != "MEDIACONNECT_FLOW" {
			return mlvBad("input device %s isn't configured to feed a MediaConnect flow", r.id)
		}
		if mlvDeviceStreaming(r) {
			return mlvConflict("input device %s is already streaming", r.id)
		}
		return st.setDeviceState(r, "STREAMING")
	})
}

func (s *Server) mlvStopDevice(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvDeviceOp(req, func(st *mlvStore, r *mlvRes) *mlvErr {
		if st.shapeDevice(r)["outputType"] != "MEDIACONNECT_FLOW" {
			return mlvBad("input device %s isn't configured to feed a MediaConnect flow", r.id)
		}
		if !mlvDeviceStreaming(r) {
			return mlvConflict("input device %s isn't streaming", r.id)
		}
		return st.setDeviceState(r, "IDLE")
	})
}

func (s *Server) mlvDeviceMaintenance(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvDeviceOp(req, func(st *mlvStore, r *mlvRes) *mlvErr {
		if r.states["deviceUpdateStatus"].status == "UPDATING" {
			return mlvConflict("input device %s is already in a maintenance window", r.id)
		}
		r.begin("deviceUpdateStatus", "UPDATING", "UP_TO_DATE", time.Now().Add(st.settle))
		return nil
	})
}

// mlvDeviceThumbnail returns the latest thumbnail of a connected device.
func (s *Server) mlvDeviceThumbnail(id string) ([]byte, string, time.Time, *mlvErr) {
	st := s.mediaLive
	defer st.lock()()
	r, err := st.live("device", "", id)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	if r.states["connectionState"].status != "CONNECTED" {
		return nil, "", time.Time{}, mlvConflict("input device %s is not connected", id)
	}
	body := mlvThumbnail()
	sum := sha256.Sum256(body)
	return body, `"` + hex.EncodeToString(sum[:8]) + `"`, r.modified, nil
}

// Transfers: stored on the device document (no output shape includes them).

func (s *Server) mlvTransferDevice(req mlvRequest) (map[string]any, *mlvErr) {
	target := rjdStr(req.in, "targetCustomerId")
	if !mlvAccountID.MatchString(target) {
		return nil, mlvBad("targetCustomerId must be a 12-digit AWS account ID")
	}
	return s.mlvDeviceOp(req, func(st *mlvStore, r *mlvRes) *mlvErr {
		if r.doc["transfer"] != nil {
			return mlvConflict("input device %s already has a transfer pending", r.id)
		}
		if st.deviceInput(r.id) != "" || mlvDeviceStreaming(r) {
			return mlvConflict("input device %s is in use", r.id)
		}
		doc := mlvCopy(r.doc)
		doc["transfer"] = map[string]any{"targetCustomerId": target, "targetRegion": rjdStr(req.in, "targetRegion"), "message": rjdStr(req.in, "transferMessage")}
		return st.replace(r, doc)
	})
}

func (s *Server) mlvListTransfers(req mlvRequest) (map[string]any, *mlvErr) {
	kind := rjdStr(req.in, "TransferType")
	if kind != "OUTGOING" && kind != "INCOMING" {
		return nil, mlvBad("transferType must be OUTGOING or INCOMING")
	}
	st := s.mediaLive
	defer st.lock()()
	var items []any
	for _, r := range st.list("device", "") {
		t := rjdMap(r.doc, "transfer")
		if t == nil || (kind == "INCOMING" && rjdStr(t, "targetCustomerId") != mlvAccount) {
			continue
		}
		items = append(items, map[string]any{"id": r.id, "message": t["message"], "targetCustomerId": t["targetCustomerId"], "transferType": kind})
	}
	return mlvPage(req.in, items, "inputDeviceTransfers")
}

// mlvEndTransfer clears a pending transfer; incoming ones must target this account.
func (s *Server) mlvEndTransfer(req mlvRequest, incoming bool) (map[string]any, *mlvErr) {
	return s.mlvDeviceOp(req, func(st *mlvStore, r *mlvRes) *mlvErr {
		t := rjdMap(r.doc, "transfer")
		if t == nil || (incoming && rjdStr(t, "targetCustomerId") != mlvAccount) {
			return mlvConflict("input device %s has no transfer pending for this account", r.id)
		}
		doc := mlvCopy(r.doc)
		delete(doc, "transfer")
		return st.replace(r, doc)
	})
}

func (s *Server) mlvAcceptTransfer(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvEndTransfer(req, true)
}

func (s *Server) mlvRejectTransfer(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvEndTransfer(req, true)
}

func (s *Server) mlvCancelTransfer(req mlvRequest) (map[string]any, *mlvErr) {
	return s.mlvEndTransfer(req, false)
}
