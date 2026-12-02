package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Blueprint optimization: InvokeBlueprintOptimizationAsync reads each
// sample's asset and ground-truth JSON from S3 (outside the lock), works out
// which blueprint fields the ground truth covers and writes the optimized
// schema to the output object. Each GetBlueprintOptimizationStatus moves the
// invocation one step, Created -> InProgress -> Success (or ClientError); on
// Success the blueprint stage takes the optimized schema and records its
// optimization samples.

const (
	bdaMaxSamples       = 20
	bdaMaxSampleBytes   = 20 << 20
	bdaMaxOptimizations = 1000
)

type bdaOptimization struct {
	arn, blueprintArn, stage string
	status, final            string
	errType, errMsg          string
	output                   map[string]any // the output S3 object
	samples                  []any
	schema                   string // the optimized schema applied on Success
	applied                  bool
}

// blueprintSchema returns a blueprint stage's schema for an optimization.
func (st *bdaStore) blueprintSchema(arn, stage string) (string, string, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	bp, err := st.blueprint(arn)
	if err != nil {
		return "", "", err
	}
	s, err := bp.stage(stage)
	if err != nil {
		return "", "", err
	}
	return s, bp.stages[s].schema, nil
}

func (s *Server) bdaInvokeOptimization(in map[string]any) ([]byte, *bdaErr) {
	target := fcObj(in, "blueprint")
	stage, schema, err := s.bedrockDataAutomation.blueprintSchema(fcStr(target, "blueprintArn"), fcStr(target, "stage"))
	if err != nil {
		return nil, err
	}
	samples := fcObjList(in["samples"])
	if len(samples) == 0 || len(samples) > bdaMaxSamples {
		return nil, bdaInvalid("samples must hold between 1 and %d samples", bdaMaxSamples)
	}
	c := s3CallerIn(in)
	opt := &bdaOptimization{blueprintArn: fcStr(target, "blueprintArn"), stage: stage, status: "Created",
		output: fcObj(fcObj(in, "outputConfiguration"), "s3Object")}
	var truths []map[string]any
	total := 0
	for i, sample := range samples {
		asset, truth := fcObj(sample, "assetS3Object"), fcObj(sample, "groundTruthS3Object")
		a, _, rerr := s.bdaReadObject(c, fcStr(asset, "s3Uri"), fcStr(asset, "version"), bdaMaxObjectBytes)
		if rerr == nil {
			var g []byte
			g, _, rerr = s.bdaReadObject(c, fcStr(truth, "s3Uri"), fcStr(truth, "version"), bdaMaxObjectBytes)
			total += len(a) + len(g)
			doc := map[string]any{}
			if rerr == nil && json.Unmarshal(g, &doc) != nil {
				rerr = fmt.Errorf("ground truth of sample %d is not a JSON object", i)
			}
			truths = append(truths, doc)
		}
		if rerr == nil && total > bdaMaxSampleBytes {
			rerr = fmt.Errorf("samples are larger than the %d MiB Stackyard reads", bdaMaxSampleBytes>>20)
		}
		if rerr != nil {
			opt.final, opt.errType, opt.errMsg = "ClientError", "ValidationException", rerr.Error()
			break
		}
		opt.samples = append(opt.samples, sample)
	}
	var writes []bdaWrite
	if opt.final == "" {
		optimized, report := bdaOptimizeSchema(schema, truths)
		bucket, key, perr := pszS3Path(fcStr(opt.output, "s3Uri"))
		if perr != nil || key == "" {
			return nil, bdaInvalid("outputConfiguration.s3Object.s3Uri must name an object")
		}
		body, _ := json.MarshalIndent(map[string]any{"blueprintArn": opt.blueprintArn, "blueprintStage": stage,
			"optimizedSchema": json.RawMessage(optimized), "report": report}, "", "  ")
		writes = []bdaWrite{{bucket: bucket, key: key, contentType: "application/json", body: body}}
		if why := s.bdaAuthorizeWrites(c, writes); why != "" {
			opt.final, opt.errType, opt.errMsg, writes = "ClientError", "AccessDeniedException", why, nil
		} else {
			opt.final, opt.schema = "Success", optimized
		}
	}
	body, berr := s.bedrockDataAutomation.addOptimization(opt, in)
	if berr != nil {
		return nil, berr
	}
	s.bdaPutAll(writes)
	return body, nil
}

// bdaOptimizeSchema adds, to each top-level property the ground truth covers,
// an instruction naming the example values, and reports the coverage.
func bdaOptimizeSchema(schema string, truths []map[string]any) (string, map[string]any) {
	doc := map[string]any{}
	_ = json.Unmarshal([]byte(schema), &doc) // checked to be an object when stored
	props, _ := doc["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	covered := []any{}
	for _, name := range names {
		var examples []string
		for _, t := range truths {
			if v, ok := t[name]; ok && len(examples) < 3 {
				examples = append(examples, fmt.Sprint(v))
			}
		}
		prop, ok := props[name].(map[string]any)
		if len(examples) == 0 || !ok {
			continue
		}
		covered = append(covered, name)
		hint := "Examples: " + strings.Join(examples, "; ")
		if inst, _ := prop["instruction"].(string); !strings.Contains(inst, hint) {
			prop["instruction"] = strings.TrimSpace(inst + " " + hint)
		}
	}
	out, _ := json.Marshal(doc)
	coverage := 0.0
	if len(names) > 0 {
		coverage = float64(len(covered)) / float64(len(names))
	}
	return string(out), map[string]any{"fields": len(names), "fieldsCovered": covered, "coverage": coverage, "samples": len(truths)}
}

func (st *bdaStore) addOptimization(opt *bdaOptimization, in map[string]any) ([]byte, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.optimizations) >= bdaMaxOptimizations {
		return nil, bdaQuota("Stackyard keeps at most %d blueprint optimizations", bdaMaxOptimizations)
	}
	if err := st.charge(len(opt.schema)); err != nil {
		return nil, err
	}
	opt.arn = bdaARN(bdaKindOptimize, bdaNewID())
	if err := st.setTags(opt.arn, in); err != nil {
		return nil, err
	}
	st.optimizations[opt.arn] = opt
	return bdaMarshal("InvokeBlueprintOptimizationAsync", map[string]any{"invocationArn": opt.arn}), nil
}

func bdaGetOptimization(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	opt := st.optimizations[fcStr(in, "invocationArn")]
	if opt == nil {
		return nil, bdaNotFound("optimization %s does not exist", fcStr(in, "invocationArn"))
	}
	switch opt.status {
	case "Created":
		opt.status = "InProgress"
	case "InProgress":
		opt.status = opt.final
	}
	if opt.status == "Success" && !opt.applied {
		opt.applied = true
		if bp := st.blueprints[opt.blueprintArn]; bp != nil && bp.stages[opt.stage] != nil {
			st.bytes += len(opt.schema) - bp.stages[opt.stage].size() // grows by the example hints only
			bp.stages[opt.stage] = &bdaBlueprintStage{schema: opt.schema, modified: now, samples: opt.samples,
				optimizedAt: now, optimizedSet: true}
		}
	}
	out := map[string]any{"status": opt.status, "outputConfiguration": map[string]any{"s3Object": opt.output}}
	if opt.status == "ClientError" {
		out["errorType"], out["errorMessage"] = opt.errType, opt.errMsg
	}
	return out, nil
}
