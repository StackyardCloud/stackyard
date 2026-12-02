package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg" // registers JPEG for image.DecodeConfig
	_ "image/png"  // registers PNG for image.DecodeConfig
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Deterministic Bedrock Data Automation output. The input's modality comes
// from its extension (overridable by the project's modality routing) or its
// leading bytes. Documents yield their text (PDF text is taken from the
// printable runs of the file), pages split on form feeds, and word and line
// statistics; images their dimensions. A blueprint's custom output fills
// each top-level schema property from a "<name>: <value>" line of the text;
// the blueprint matching the most fields wins.

const (
	bdarMaxTextBytes = 1 << 20
	bdarMaxPages     = 500
	bdarMaxFields    = 200
)

type bdarJob struct {
	config     map[string]any
	blueprints []bdaBlueprintRef
}

type bdarResult struct {
	modality             string
	standard, custom     []byte
	customStatus, digest string
}

var bdarExtModality = map[string]string{
	".pdf": "DOCUMENT", ".txt": "DOCUMENT", ".md": "DOCUMENT", ".html": "DOCUMENT", ".htm": "DOCUMENT", ".csv": "DOCUMENT",
	".json": "DOCUMENT", ".docx": "DOCUMENT", ".tif": "DOCUMENT", ".tiff": "DOCUMENT",
	".png": "IMAGE", ".jpg": "IMAGE", ".jpeg": "IMAGE", ".webp": "IMAGE",
	".mp3": "AUDIO", ".wav": "AUDIO", ".flac": "AUDIO", ".m4a": "AUDIO", ".ogg": "AUDIO", ".amr": "AUDIO",
	".mp4": "VIDEO", ".mov": "VIDEO", ".mkv": "VIDEO", ".webm": "VIDEO", ".avi": "VIDEO",
}

// bdarRoutingKey is the modalityRouting member for an extension.
var bdarRoutingKey = map[string]string{".jpg": "jpeg", ".jpeg": "jpeg", ".png": "png", ".mp4": "mp4", ".mov": "mov"}

func bdarModality(data []byte, name, ctype string, cfg map[string]any) string {
	ext := strings.ToLower(path.Ext(name))
	if key := bdarRoutingKey[ext]; key != "" {
		if routed := fcStr(fcObj(fcObj(cfg, "overrideConfiguration"), "modalityRouting"), key); routed != "" {
			return routed
		}
	}
	if m := bdarExtModality[ext]; m != "" {
		return m
	}
	switch {
	case bytes.HasPrefix(data, []byte("%PDF")):
		return "DOCUMENT"
	case bytes.HasPrefix(data, []byte("\x89PNG")), bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "IMAGE"
	case strings.HasPrefix(ctype, "audio/"):
		return "AUDIO"
	case strings.HasPrefix(ctype, "video/"):
		return "VIDEO"
	case utf8.Valid(data):
		return "DOCUMENT"
	}
	return ""
}

var bdarPrintableRun = regexp.MustCompile(`[ -~]{4,}`)

// bdarText returns the text of a document: UTF-8 as is, otherwise the
// printable runs (enough for the text strings of simple PDFs).
func bdarText(data []byte) string {
	text := ""
	if utf8.Valid(data) && !bytes.HasPrefix(data, []byte("%PDF")) {
		text = string(data)
	} else {
		var b strings.Builder
		for _, run := range bdarPrintableRun.FindAll(data, -1) {
			if b.Len()+len(run) > bdarMaxTextBytes {
				break
			}
			b.Write(run)
			b.WriteByte('\n')
		}
		text = b.String()
	}
	if len(text) > bdarMaxTextBytes {
		text = strings.ToValidUTF8(text[:bdarMaxTextBytes], "")
	}
	return text
}

func bdarSummary(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if i := strings.IndexAny(text, ".!?"); i >= 0 && i < 300 {
		return text[:i+1]
	}
	if len(text) > 300 {
		return strings.ToValidUTF8(text[:300], "") + "..."
	}
	return text
}

func bdarStateOn(m map[string]any, key string) bool {
	return fcStr(fcObj(m, key), "state") == "ENABLED"
}

// bdarStandard builds the standard output of one asset.
func bdarStandard(data []byte, name, modality, text string, cfg map[string]any, digest string) map[string]any {
	std := fcObj(cfg, "standardOutputConfiguration")
	meta := map[string]any{"asset_id": "0", "semantic_modality": modality, "source": name,
		"content_length": len(data), "sha256": digest}
	out := map[string]any{"metadata": meta}
	switch modality {
	case "DOCUMENT":
		doc := fcObj(std, "document")
		pages := strings.Split(text, "\f")
		if len(pages) > bdarMaxPages {
			pages = pages[:bdarMaxPages]
		}
		lines := 0
		for _, l := range strings.Split(text, "\n") {
			if strings.TrimSpace(l) != "" {
				lines++
			}
		}
		meta["number_of_pages"] = len(pages)
		body := map[string]any{"representation": map[string]any{"text": text, "markdown": text},
			"statistics": map[string]any{"word_count": len(strings.Fields(text)), "line_count": lines, "page_count": len(pages)}}
		if doc == nil || bdarStateOn(doc, "generativeField") {
			body["summary"] = bdarSummary(text)
		}
		out["document"] = body
		granular := map[string]bool{}
		for _, t := range fcStrs(fcObj(fcObj(doc, "extraction"), "granularity"), "types") {
			granular[t] = true
		}
		if doc == nil || granular["PAGE"] {
			list := make([]any, 0, len(pages))
			for i, p := range pages {
				list = append(list, map[string]any{"page_index": i, "representation": map[string]any{"text": p}})
			}
			out["pages"] = list
		}
	case "IMAGE":
		img := map[string]any{"summary": fmt.Sprintf("An image of %d bytes.", len(data))}
		if c, format, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			meta["image_width"] = c.Width
			meta["image_height"] = c.Height
			img["summary"] = fmt.Sprintf("A %dx%d %s image.", c.Width, c.Height, format)
		}
		out["image"] = img
	default:
		key := strings.ToLower(modality)
		out[key] = map[string]any{"summary": fmt.Sprintf("A %s asset of %d bytes.", key, len(data))}
	}
	return out
}

// bdarFieldValues reads "<name>: <value>" lines (case-insensitive,
// underscores and spaces alike) into a map keyed by normalized name.
func bdarFieldValues(text string) map[string]string {
	norm := func(s string) string {
		return strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(s, "_", " ")), " "))
	}
	out := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		if i >= 100000 {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok || len(k) > 128 {
			continue
		}
		if key := norm(k); key != "" {
			if _, seen := out[key]; !seen {
				out[key] = strings.TrimSpace(v)
			}
		}
	}
	return out
}

// bdarCustom fills a blueprint's top-level properties from the text.
func bdarCustom(bp bdaBlueprintRef, values map[string]string) (map[string]any, int, int) {
	doc := map[string]any{}
	_ = json.Unmarshal([]byte(bp.schema), &doc)
	props, _ := doc["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for n := range props {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > bdarMaxFields {
		names = names[:bdarMaxFields]
	}
	result, found := map[string]any{}, 0
	for _, n := range names {
		v, ok := values[strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(n, "_", " ")), " "))]
		if !ok {
			result[n] = nil
			continue
		}
		found++
		prop, _ := props[n].(map[string]any)
		switch t, _ := prop["type"].(string); t {
		case "number", "integer":
			if f, err := strconv.ParseFloat(strings.ReplaceAll(v, ",", ""), 64); err == nil {
				result[n] = f
				continue
			}
		case "boolean":
			if b, err := strconv.ParseBool(strings.ToLower(v)); err == nil {
				result[n] = b
				continue
			}
		}
		result[n] = v
	}
	return result, found, len(names)
}

// bdarExtract produces an invocation's outputs, or why the input can't be
// processed.
func bdarExtract(data []byte, name, ctype string, job bdarJob) (bdarResult, string) {
	modality := bdarModality(data, name, ctype, job.config)
	if modality == "" {
		return bdarResult{}, "the input's format is not supported"
	}
	sum := sha256.Sum256(data)
	res := bdarResult{modality: modality, digest: hex.EncodeToString(sum[:])}
	text := ""
	if modality == "DOCUMENT" {
		text = bdarText(data)
	}
	res.standard, _ = json.Marshal(bdarStandard(data, name, modality, text, job.config, res.digest))
	if len(job.blueprints) == 0 {
		return res, ""
	}
	values := bdarFieldValues(text)
	best, bestFound, bestTotal := -1, 0, 0
	var bestResult map[string]any
	for i, bp := range job.blueprints {
		if bp.kind != modality {
			continue
		}
		result, found, total := bdarCustom(bp, values)
		if best < 0 || found > bestFound {
			best, bestFound, bestTotal, bestResult = i, found, total, result
		}
	}
	res.customStatus = "NO_MATCH"
	custom := map[string]any{"matched_blueprint": nil, "inference_result": map[string]any{}}
	if best >= 0 && bestFound > 0 {
		bp := job.blueprints[best]
		res.customStatus = "MATCH"
		custom = map[string]any{"matched_blueprint": map[string]any{"arn": bp.arn, "name": bp.name,
			"confidence": float64(bestFound) / float64(max(bestTotal, 1))},
			"document_class": map[string]any{"type": bp.name}, "inference_result": bestResult}
	}
	res.custom, _ = json.Marshal(custom)
	return res, ""
}

// bdarOutputWrites lays out an invocation's results under prefix/id:
// job_metadata.json, 0/standard_output/0/result.json and, with blueprints,
// 0/custom_output/0/result.json. It returns the writes and the metadata URI.
func bdarOutputWrites(prefix, id, source string, res bdarResult) ([]bdaWrite, string, *bdaErr) {
	at := func(name string) (bdaWrite, *bdaErr) {
		bucket, key, err := bdaJoinKey(prefix, id+"/"+name)
		if err != nil {
			return bdaWrite{}, bdaInvalid("%s", err.Error())
		}
		return bdaWrite{bucket: bucket, key: key, contentType: "application/json"}, nil
	}
	std, err := at("0/standard_output/0/result.json")
	if err != nil {
		return nil, "", err
	}
	std.body = res.standard
	segment := map[string]any{"segment_index": 0, "standard_output_path": std.uri()}
	writes := []bdaWrite{std}
	if res.custom != nil {
		custom, err := at("0/custom_output/0/result.json")
		if err != nil {
			return nil, "", err
		}
		custom.body = res.custom
		segment["custom_output_path"], segment["custom_output_status"] = custom.uri(), res.customStatus
		writes = append(writes, custom)
	}
	meta, err := at("job_metadata.json")
	if err != nil {
		return nil, "", err
	}
	meta.body, _ = json.MarshalIndent(map[string]any{"job_id": id, "job_status": "PROCESSED", "semantic_modality": res.modality,
		"output_metadata": []any{map[string]any{"asset_id": 0, "asset_input_path": map[string]any{"s3_path": source},
			"segment_metadata": []any{segment}}}}, "", "  ")
	return append(writes, meta), meta.uri(), nil
}
