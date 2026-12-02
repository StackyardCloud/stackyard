package server

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// The S3 side of MediaConvert. A job's plan is worked out when it is
// submitted (inputs, the bucket and key of each file its output groups
// write, and output details); keys are bounded to S3's 1024 bytes before
// they are built, the plan counts toward the store's byte budget, and the
// write list is dropped once the job ends. The upload step builds each
// placeholder body as it writes, reads every input and writes every
// output on the caller's behalf as mediaconvert.amazonaws.com, authorized
// with authorizeServiceS3As. A refused or missing input fails the job with
// the same error, and nothing is written unless every input and every
// output is allowed. Nothing here runs under the store lock.

const (
	mcvServicePrincipal = "mediaconvert.amazonaws.com"
	mcvMaxInputs        = 20
	mcvMaxGroups        = 20
	mcvMaxOutputs       = 20
	mcvMaxWrites        = 500
	mcvMaxProbeFiles    = 10
	mcvMaxInputBytes    = 512 << 20
	// ponytail: every input is reported as 10 seconds long.
	mcvInputDurationMs = 10000
	mcvErrInput        = 1030
	mcvErrOutput       = 1432
	mcvMaxKeyBytes     = 1024 // S3's object key limit
	mcvMaxURIBytes     = 2048 // destinations and file inputs
	mcvMaxNameBytes    = 256  // nameModifier and extension
)

type mcvPlan struct {
	inputs                   []string
	writes                   []mcvTarget
	details                  []any
	audioCodecs, videoCodecs []string
}

// mcvTarget is one file a job writes; its body is built at write time.
type mcvTarget struct{ bucket, key string }

// bytes is what the plan holds in memory, for the store's byte budget.
func (p mcvPlan) bytes() int {
	n := 0
	for _, w := range p.writes {
		n += len(w.bucket) + len(w.key)
	}
	for _, list := range [][]string{p.inputs, p.audioCodecs, p.videoCodecs} {
		for _, v := range list {
			n += len(v)
		}
	}
	return n
}

// writeBytes is what the write list alone holds.
func (p mcvPlan) writeBytes() int {
	n := 0
	for _, w := range p.writes {
		n += len(w.bucket) + len(w.key)
	}
	return n
}

type mcvRun struct {
	id     string
	plan   mcvPlan
	caller s3Caller
}

type mcvResult struct {
	id      string
	errCode int
	errMsg  string
}

type mcvOut struct {
	mod, ext      string
	width, height int
	video         bool
}

type mcvGroup struct {
	typ, dest string
	outputs   []mcvOut
}

var mcvGroupKeys = map[string]string{"FILE_GROUP_SETTINGS": "fileGroupSettings", "HLS_GROUP_SETTINGS": "hlsGroupSettings",
	"DASH_ISO_GROUP_SETTINGS": "dashIsoGroupSettings", "MS_SMOOTH_GROUP_SETTINGS": "msSmoothGroupSettings", "CMAF_GROUP_SETTINGS": "cmafGroupSettings"}

var mcvContainerExt = map[string]string{"MP4": "mp4", "MOV": "mov", "MXF": "mxf", "M2TS": "m2ts", "WEBM": "webm", "OGG": "ogg",
	"F4V": "f4v", "GIF": "gif", "ISMV": "ismv", "CMFC": "cmfv", "M3U8": "ts", "MPD": "mp4", "Y4M": "y4m", "RAW": "h264"}

// checkOutputGroups resolves output groups (presets included) and checks
// their bounds; destinations may be missing in templates.
func (st *mcvStore) checkOutputGroups(settings map[string]any) ([]mcvGroup, *bdaErr) {
	groups := fcObjList(settings["outputGroups"])
	if len(groups) > mcvMaxGroups {
		return nil, mcvBad("Stackyard runs at most %d output groups per job", mcvMaxGroups)
	}
	out := make([]mcvGroup, 0, len(groups))
	for gi, g := range groups {
		ogs := fcObj(g, "outputGroupSettings")
		typ := fcStr(ogs, "type")
		if typ == "" {
			typ = "FILE_GROUP_SETTINGS"
		}
		outputs := fcObjList(g["outputs"])
		if len(outputs) == 0 || len(outputs) > mcvMaxOutputs {
			return nil, mcvBad("output group %d needs 1 to %d outputs", gi+1, mcvMaxOutputs)
		}
		grp := mcvGroup{typ: typ, dest: fcStr(fcObj(ogs, mcvGroupKeys[typ]), "destination")}
		if len(grp.dest) > mcvMaxURIBytes {
			return nil, mcvBad("output group %d destination is longer than %d bytes", gi+1, mcvMaxURIBytes)
		}
		for _, o := range outputs {
			res, err := st.resolveOutput(o)
			if err != nil {
				return nil, err
			}
			grp.outputs = append(grp.outputs, res)
		}
		out = append(out, grp)
	}
	return out, nil
}

// resolveOutput lays an output over its preset and works out its file
// extension and picture size.
func (st *mcvStore) resolveOutput(o map[string]any) (mcvOut, *bdaErr) {
	settings := o
	if name := fcStr(o, "preset"); name != "" {
		p := st.res["presets"][mcvRefName("presets", name)]
		if p == nil {
			return mcvOut{}, mcvBad("preset %s does not exist", name)
		}
		settings = mcvFields(fcObj(p.fields, "settings"), o)
	}
	vd := fcObj(settings, "videoDescription")
	res := mcvOut{mod: fcStr(o, "nameModifier"), ext: fcStr(o, "extension"), video: vd != nil, width: 1920, height: 1080}
	if len(res.mod) > mcvMaxNameBytes || len(res.ext) > mcvMaxNameBytes {
		return mcvOut{}, mcvBad("nameModifier and extension are at most %d bytes", mcvMaxNameBytes)
	}
	if w, ok := fcNum(vd, "width"); ok {
		res.width = int(w)
	}
	if h, ok := fcNum(vd, "height"); ok {
		res.height = int(h)
	}
	if res.ext == "" {
		container := fcStr(fcObj(settings, "containerSettings"), "container")
		res.ext = mcvContainerExt[container]
		switch {
		case container == "RAW" && fcStr(fcObj(vd, "codecSettings"), "codec") == "FRAME_CAPTURE":
			res.ext = "jpg"
		case res.ext == "":
			res.ext = "mp4"
		}
	}
	return res, nil
}

// planJob works out what a job reads and writes.
func (st *mcvStore) planJob(settings map[string]any) (mcvPlan, *bdaErr) {
	plan := mcvPlan{}
	inputs := fcObjList(settings["inputs"])
	if len(inputs) == 0 || len(inputs) > mcvMaxInputs {
		return plan, mcvBad("a job needs 1 to %d inputs", mcvMaxInputs)
	}
	for _, in := range inputs {
		uri := fcStr(in, "fileInput")
		if len(uri) > mcvMaxURIBytes {
			return plan, mcvBad("fileInput is longer than %d bytes", mcvMaxURIBytes)
		}
		plan.inputs = append(plan.inputs, uri)
	}
	groups, err := st.checkOutputGroups(settings)
	if err != nil {
		return plan, err
	}
	if len(groups) == 0 {
		return plan, mcvBad("a job needs at least one output group")
	}
	base := path.Base(plan.inputs[0])
	base = strings.TrimSuffix(base, path.Ext(base))
	seen := map[string]bool{}
	for gi, g := range groups {
		if !strings.HasPrefix(g.dest, "s3://") {
			return plan, mcvBad("output group %d needs an s3:// destination", gi+1)
		}
		if n := mcvLongestKey(g, base); n > mcvMaxKeyBytes {
			return plan, mcvBad("output group %d would write an object key of %d bytes; S3 keys are at most %d", gi+1, n, mcvMaxKeyBytes)
		}
		keys := mcvGroupFiles(g, base)
		if len(plan.writes)+len(keys) > mcvMaxWrites {
			return plan, mcvBad("Stackyard writes at most %d files per job", mcvMaxWrites)
		}
		details := make([]any, 0, len(g.outputs))
		for _, o := range g.outputs {
			d := map[string]any{"durationInMs": mcvInputDurationMs * len(plan.inputs)}
			if o.video {
				d["videoDetails"] = map[string]any{"widthInPx": o.width, "heightInPx": o.height}
			}
			details = append(details, d)
		}
		plan.details = append(plan.details, map[string]any{"outputDetails": details})
		for _, k := range keys {
			bucket, key, perr := pszS3Path(k)
			if perr != nil || bucket == "" || key == "" {
				return plan, mcvBad("output group %d destination %s is not a valid S3 location", gi+1, g.dest)
			}
			if seen[k] {
				return plan, mcvBad("two outputs write %s; give them different nameModifier values", k)
			}
			seen[k] = true
			plan.writes = append(plan.writes, mcvTarget{bucket: bucket, key: key})
		}
	}
	for _, o := range fcObjList(settings["outputGroups"]) {
		for _, out := range fcObjList(o["outputs"]) {
			if c := fcStr(fcObj(fcObj(out, "videoDescription"), "codecSettings"), "codec"); c != "" {
				plan.videoCodecs = append(plan.videoCodecs, c)
			}
			for _, a := range fcObjList(out["audioDescriptions"]) {
				if c := fcStr(fcObj(a, "codecSettings"), "codec"); c != "" {
					plan.audioCodecs = append(plan.audioCodecs, c)
				}
			}
		}
	}
	return plan, nil
}

// mcvLongestKey is the length of the longest object key mcvGroupFiles
// would build for g, worked out without building any of them.
func mcvLongestKey(g mcvGroup, inputBase string) int {
	prefix, base := g.dest, inputBase
	if !strings.HasSuffix(g.dest, "/") {
		i := strings.LastIndex(g.dest, "/")
		prefix, base = g.dest[:i+1], g.dest[i+1:]
	}
	_, keyPrefix, _ := pszS3Path(prefix)
	longest := len(".ismc") // the longest manifest suffix
	for _, o := range g.outputs {
		suffix := len("_00001.ts")
		if g.typ == "FILE_GROUP_SETTINGS" || g.typ == "" {
			suffix = 1 + len(o.ext)
		}
		longest = max(longest, len(o.mod)+suffix)
	}
	return len(keyPrefix) + len(base) + longest
}

// mcvGroupFiles names the files an output group writes, as MediaConvert
// does: a destination ending in "/" uses the input's base name, otherwise
// its last segment is the base name; outputs append their nameModifier.
func mcvGroupFiles(g mcvGroup, inputBase string) []string {
	prefix, base := g.dest, inputBase
	if !strings.HasSuffix(g.dest, "/") {
		i := strings.LastIndex(g.dest, "/")
		prefix, base = g.dest[:i+1], g.dest[i+1:]
	}
	stem := prefix + base
	var files []string
	switch g.typ {
	case "HLS_GROUP_SETTINGS":
		files = append(files, stem+".m3u8")
		for _, o := range g.outputs {
			files = append(files, stem+o.mod+".m3u8", stem+o.mod+"_00001.ts")
		}
	case "DASH_ISO_GROUP_SETTINGS":
		files = append(files, stem+".mpd")
		for _, o := range g.outputs {
			files = append(files, stem+o.mod+".mp4")
		}
	case "CMAF_GROUP_SETTINGS":
		files = append(files, stem+".m3u8", stem+".mpd")
		for _, o := range g.outputs {
			ext := ".cmfa"
			if o.video {
				ext = ".cmfv"
			}
			files = append(files, stem+o.mod+ext)
		}
	case "MS_SMOOTH_GROUP_SETTINGS":
		files = append(files, stem+".ism", stem+".ismc")
		for _, o := range g.outputs {
			files = append(files, stem+o.mod+".ismv")
		}
	default:
		for _, o := range g.outputs {
			files = append(files, stem+o.mod+"."+o.ext)
		}
	}
	return files
}

func mcvContentType(name string) string {
	switch path.Ext(name) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".mpd":
		return "application/dash+xml"
	case ".ts", ".m2ts":
		return "video/MP2T"
	case ".mp4", ".cmfv", ".ismv":
		return "video/mp4"
	case ".cmfa":
		return "audio/mp4"
	case ".jpg":
		return "image/jpeg"
	}
	return "application/octet-stream"
}

// mcvReadInput reads one S3 input for c; a refused and a missing object
// give the same error.
func (s *Server) mcvReadInput(c s3Caller, uri string) (int, string, time.Time, string, bool) {
	bucket, key, err := pszS3Path(uri)
	if err != nil || key == "" || !s.authorizeServiceS3As(c, mcvServicePrincipal, bucket, key, "s3:GetObject") {
		return 0, "", time.Time{}, "", false
	}
	obj, err := s.s3.GetObject(bucket, key)
	if err != nil {
		return 0, "", time.Time{}, "", false
	}
	return obj.SizeBytes, obj.ETag, obj.UpdatedAt, obj.ContentType, true
}

// mcvExecute runs a job's upload step against Stackyard S3.
func (s *Server) mcvExecute(run mcvRun) mcvResult {
	res := mcvResult{id: run.id}
	for _, uri := range run.plan.inputs {
		if !strings.HasPrefix(uri, "s3://") {
			res.errCode, res.errMsg = mcvErrInput, fmt.Sprintf("Unable to open input file [%s]: Stackyard reads inputs only from S3", uri)
			return res
		}
		size, _, _, _, ok := s.mcvReadInput(run.caller, uri)
		if !ok {
			res.errCode, res.errMsg = mcvErrInput, fmt.Sprintf("Unable to open input file [%s]: access denied or the object does not exist", uri)
			return res
		}
		if size > mcvMaxInputBytes {
			res.errCode, res.errMsg = mcvErrInput, fmt.Sprintf("Input file [%s] is larger than the %d bytes Stackyard transcodes", uri, mcvMaxInputBytes)
			return res
		}
	}
	for _, w := range run.plan.writes {
		if _, err := s.s3.GetBucket(w.bucket); err != nil || !s.authorizeServiceS3As(run.caller, mcvServicePrincipal, w.bucket, w.key, "s3:PutObject") {
			res.errCode, res.errMsg = mcvErrOutput, fmt.Sprintf("Unable to write to output file [s3://%s/%s]: access denied or the bucket does not exist", w.bucket, w.key)
			return res
		}
	}
	for _, w := range run.plan.writes {
		uri := "s3://" + w.bucket + "/" + w.key
		body := []byte(fmt.Sprintf("Stackyard MediaConvert placeholder\njob: %s\nfile: %s\n", run.id, uri))
		if _, err := s.s3.PutObject(w.bucket, w.key, mcvContentType(w.key), body, nil, "", ""); err != nil {
			res.errCode, res.errMsg = mcvErrOutput, fmt.Sprintf("Unable to write to output file [%s]: %v", uri, err)
			return res
		}
	}
	return res
}

var mcvProbeFormats = map[string]string{".mp4": "mp4", ".m4v": "mp4", ".mov": "quicktime", ".mkv": "matroska", ".webm": "webm",
	".mxf": "mxf", ".wav": "wave", ".avi": "avi", ".ts": "mpegts", ".m2ts": "mpegts", ".mpg": "mpegps", ".mp3": "mp3",
	".flac": "flac", ".ogg": "ogg", ".3gp": "three_gp", ".aac": "aac", ".ac3": "ac3"}

var mcvAudioOnly = map[string]bool{"wave": true, "mp3": true, "flac": true, "aac": true, "ac3": true}

// mcvProbe reports a deterministic container description for each S3 file.
func (s *Server) mcvProbe(in map[string]any) (map[string]any, *bdaErr) {
	files := fcObjList(in["inputFiles"])
	if len(files) == 0 || len(files) > mcvMaxProbeFiles {
		return nil, mcvBad("Probe takes 1 to %d input files", mcvMaxProbeFiles)
	}
	c := s3CallerIn(in)
	results := make([]any, 0, len(files))
	for _, f := range files {
		uri := fcStr(f, "fileUrl")
		format, known := mcvProbeFormats[strings.ToLower(path.Ext(uri))]
		if !strings.HasPrefix(uri, "s3://") {
			return nil, mcvBad("Stackyard probes only s3:// files, not %s", uri)
		}
		size, etag, modified, ctype, ok := s.mcvReadInput(c, uri)
		if !ok {
			return nil, mcvBad("Unable to open input file [%s]: access denied or the object does not exist", uri)
		}
		if !known {
			return nil, bdaError(422, "UnprocessableEntityException", "input file %s is not a recognized media container", uri)
		}
		secs := float64(mcvInputDurationMs) / 1000
		tracks := []any{map[string]any{"index": 1, "trackType": "audio", "codec": "AAC", "duration": secs,
			"audioProperties": map[string]any{"channels": 2, "sampleRate": 48000, "bitDepth": 16, "languageCode": "eng"}}}
		mapping := map[string]any{"audioTrackIndexes": []any{1}}
		if !mcvAudioOnly[format] {
			tracks = append([]any{map[string]any{"index": 0, "trackType": "video", "codec": "AVC", "duration": secs,
				"videoProperties": map[string]any{"width": 1920, "height": 1080, "bitDepth": 8,
					"frameRate": map[string]any{"numerator": 30, "denominator": 1}}}}, tracks...)
			mapping["videoTrackIndexes"] = []any{0}
		}
		results = append(results, map[string]any{
			"container":     map[string]any{"format": format, "duration": secs, "bitRate": int64(size) * 8 * 1000 / mcvInputDurationMs, "tracks": tracks},
			"metadata":      map[string]any{"eTag": etag, "fileSize": size, "lastModified": mcvEpoch(modified), "mimeType": ctype},
			"trackMappings": []any{mapping},
		})
	}
	return map[string]any{"probeResults": results}, nil
}

// mcvVersions are the job engine versions Stackyard offers, newest first.
var mcvVersions = []struct {
	version string
	expires time.Time
}{
	{"2025-06-30", time.Date(2027, 6, 30, 0, 0, 0, 0, time.UTC)},
	{"2024-12-16", time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)},
	{"2024-06-17", time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC)},
}

func mcvKnownVersion(v string) bool {
	for _, ver := range mcvVersions {
		if ver.version == v {
			return true
		}
	}
	return false
}

func mcvVersionUsed(requested string) string {
	if requested != "" {
		return requested
	}
	return mcvVersions[0].version
}

func mcvListVersions(in map[string]any) (map[string]any, *bdaErr) {
	size, _ := fcNum(in, "MaxResults")
	start, end, next, err := mcvPage(len(mcvVersions), fcStr(in, "NextToken"), size)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, min(end-start, mcvMaxPage))
	for _, v := range mcvVersions[start:end] {
		out = append(out, map[string]any{"version": v.version, "expirationDate": mcvEpoch(v.expires)})
	}
	res := map[string]any{"versions": out}
	if next != "" {
		res["nextToken"] = next
	}
	return res, nil
}

type mcvSystemResource struct {
	name   string
	fields map[string]any
}

func mcvPresetSettings(container string, width, height, bitrate int) map[string]any {
	return map[string]any{
		"containerSettings": map[string]any{"container": container},
		"videoDescription": map[string]any{"width": width, "height": height, "codecSettings": map[string]any{"codec": "H_264",
			"h264Settings": map[string]any{"rateControlMode": "QVBR", "maxBitrate": bitrate, "sceneChangeDetect": "TRANSITION_DETECTION"}}},
		"audioDescriptions": []any{map[string]any{"codecSettings": map[string]any{"codec": "AAC",
			"aacSettings": map[string]any{"bitrate": 96000, "codingMode": "CODING_MODE_2_0", "sampleRate": 48000}}}},
	}
}

// mcvSystemPresets is a small built-in catalog of system presets.
func mcvSystemPresets() []mcvSystemResource {
	preset := func(name, category, desc, container string, w, h, bitrate int) mcvSystemResource {
		return mcvSystemResource{name: name, fields: map[string]any{"category": category, "description": desc,
			"settings": mcvPresetSettings(container, w, h, bitrate)}}
	}
	return []mcvSystemResource{
		preset("System-Generic_Hd_Mp4_Avc_Aac_16x9_1920x1080p_24Hz_6Mbps", "GENERIC", "MP4, AVC 1920x1080p, AAC stereo", "MP4", 1920, 1080, 6000000),
		preset("System-Generic_Hd_Mp4_Avc_Aac_16x9_1280x720p_24Hz_4.5Mbps", "GENERIC", "MP4, AVC 1280x720p, AAC stereo", "MP4", 1280, 720, 4500000),
		preset("System-Ott_Hls_Ts_Avc_Aac_16x9_1920x1080p_30Hz_8.5Mbps", "OTT-HLS", "HLS TS, AVC 1920x1080p, AAC stereo", "M3U8", 1920, 1080, 8500000),
		preset("System-Ott_Hls_Ts_Avc_Aac_16x9_1280x720p_30Hz_5.0Mbps", "OTT-HLS", "HLS TS, AVC 1280x720p, AAC stereo", "M3U8", 1280, 720, 5000000),
		preset("System-Ott_Dash_Mp4_Avc_16x9_1920x1080p_30Hz_8.5Mbps", "OTT-DASH", "DASH MP4, AVC 1920x1080p", "MPD", 1920, 1080, 8500000),
	}
}

// mcvSystemTemplates is a small built-in catalog of system job templates
// built from the system presets; jobs add inputs and a destination.
func mcvSystemTemplates() []mcvSystemResource {
	group := func(typ, key, suffix string, presets ...string) map[string]any {
		outputs := make([]any, 0, len(presets))
		for i, p := range presets {
			outputs = append(outputs, map[string]any{"preset": p, "nameModifier": fmt.Sprintf("_%s%d", suffix, i+1)})
		}
		return map[string]any{"outputGroupSettings": map[string]any{"type": typ, key: map[string]any{}}, "outputs": outputs}
	}
	return []mcvSystemResource{
		{name: "System-Ott_Hls_Ts_Avc_Aac", fields: map[string]any{"category": "OTT-HLS", "description": "HLS ladder of AVC renditions with AAC audio",
			"settings": map[string]any{"outputGroups": []any{group("HLS_GROUP_SETTINGS", "hlsGroupSettings", "hls",
				"System-Ott_Hls_Ts_Avc_Aac_16x9_1920x1080p_30Hz_8.5Mbps", "System-Ott_Hls_Ts_Avc_Aac_16x9_1280x720p_30Hz_5.0Mbps")}}}},
		{name: "System-Generic_Mp4_Hd", fields: map[string]any{"category": "GENERIC", "description": "MP4 files at 1080p and 720p",
			"settings": map[string]any{"outputGroups": []any{group("FILE_GROUP_SETTINGS", "fileGroupSettings", "mp4",
				"System-Generic_Hd_Mp4_Avc_Aac_16x9_1920x1080p_24Hz_6Mbps", "System-Generic_Hd_Mp4_Avc_Aac_16x9_1280x720p_24Hz_4.5Mbps")}}}},
	}
}
