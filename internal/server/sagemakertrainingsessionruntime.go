package server

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// SageMaker Training Session Runtime (training-session-runtime.sagemaker,
// REST JSON, signed "sagemaker"): training and sampling operations on a
// training session created with the SageMaker control plane
// (sagemaker_jobs.go). The session must be Created or Running; training
// operations must arrive in sequence-number order, and both kinds add to the
// session's billable token usage. Operations go Pending -> InProgress ->
// Completed (or Failed) as their results are fetched. Results are
// deterministic: losses fall as optimizer steps accumulate, and sampled
// tokens depend on the prompt, seed and loaded weights. The router claims
// only this model's paths, without an X-Amz-Target; the SageMaker store is
// called with this store's lock released.

const (
	smtsrHost        = "training-session-runtime.sagemaker."
	smtsrMaxBody     = 4 << 20
	smtsrMaxOps      = 20000
	smtsrMaxStates   = 2000
	smtsrMaxBytes    = 64 << 20 // stored operation results across sessions
	smtsrMaxDatums   = 256
	smtsrMaxTokens   = 65536
	smtsrMaxTopK     = 20
	smtsrMaxSaved    = 200
	smtsrVocabulary  = 32000
	smtsrStatusFirst = "Pending"
)

type smtsrOp struct {
	status, final, errMsg string
	result                map[string]any
	tokens                int64
	size                  int // marshalled size of result
}

type smtsrOpRef struct{ uid, id string }

type smtsrState struct {
	ops         map[string]*smtsrOp
	tokens      map[string]string // client token -> operation ID
	saved       map[string]string // model package ARN -> "weights" or "state"
	savedSteps  map[string]int
	steps       int
	pendingLoss float64
	pending     bool
	sampler     string
	nextPackage int
}

type smtsrStore struct {
	mu     sync.Mutex
	states map[string]*smtsrState
	order  []string
	fifo   []smtsrOpRef // operations oldest first, for eviction
	bytes  int
}

func newSageMakerTrainingSessionRuntimeStore() *smtsrStore {
	return &smtsrStore{states: map[string]*smtsrState{}}
}

func (st *smtsrStore) state(uid string) *smtsrState {
	if s := st.states[uid]; s != nil {
		return s
	}
	if len(st.order) >= smtsrMaxStates { // forget the oldest session's operations
		for _, op := range st.states[st.order[0]].ops {
			st.bytes -= op.size
		}
		delete(st.states, st.order[0])
		st.order = st.order[1:]
	}
	s := &smtsrState{ops: map[string]*smtsrOp{}, tokens: map[string]string{}, saved: map[string]string{}, savedSteps: map[string]int{}}
	st.states[uid] = s
	st.order = append(st.order, uid)
	return s
}

// add stores an operation, forgetting the oldest operations (of any
// session) while more than smtsrMaxOps or smtsrMaxBytes are kept.
func (st *smtsrStore) add(uid string, op *smtsrOp) string {
	raw, _ := json.Marshal(op.result)
	op.size = len(raw)
	id := bdaNewID()
	st.state(uid).ops[id] = op
	st.fifo = append(st.fifo, smtsrOpRef{uid, id})
	st.bytes += op.size
	for len(st.fifo) > 1 && (len(st.fifo) > smtsrMaxOps || st.bytes > smtsrMaxBytes) {
		ref := st.fifo[0]
		st.fifo = st.fifo[1:]
		if s := st.states[ref.uid]; s != nil && s.ops[ref.id] != nil {
			st.bytes -= s.ops[ref.id].size
			delete(s.ops, ref.id)
		}
	}
	return id
}

func smtsrClaims(r *http.Request) (bdaRESTOp, map[string]string, bool) {
	if !sagemakerDataPlaneClaims(r, smtsrHost) {
		return bdaRESTOp{}, nil, false
	}
	return bdaRoute(smtsrOperations, r.Method, rawRequestPath(r))
}

func (s *Server) handleSageMakerTrainingSessionRuntimeRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	op, params, ok := smtsrClaims(r)
	if !ok {
		return false
	}
	payload := ""
	if strings.HasPrefix(op.Name, "SampleTrainingSession") {
		payload = "body"
	}
	req, derr := s.bdaDecodeREST(r, awsmodels.SageMakerTrainingSessionRuntimeModel(), op, params, smtsrMaxBody, "sagemaker", payload)
	if derr != nil {
		respondBDAError(w, derr)
		return true
	}
	var out map[string]any
	switch op.Name {
	case "ExecuteTrainingOperation":
		out, derr = s.smtsrExecuteTraining(req.in)
	case "ExecuteSamplingOperation":
		out, derr = s.smtsrExecuteSampling(req.in)
	case "GetTrainingOperationResult", "GetSamplingOperationResult":
		out, derr = s.smtsrGetResult(req.in)
	default:
		derr = s.smtsrSampleBlob(w, req, op.Name == "SampleTrainingSessionWithResponseStream")
		if derr == nil {
			return true
		}
	}
	if derr != nil {
		respondBDAError(w, derr)
		return true
	}
	m := awsmodels.SageMakerTrainingSessionRuntimeModel()
	body, _ := json.Marshal(m.Conform(m.Operations[op.Name].Output, out))
	respondBDAJSON(w, http.StatusOK, body)
	return true
}

// smtsrUseSession admits an operation through the SageMaker store.
func (s *Server) smtsrUseSession(name string, seq int64, usage smtsrUsage) (string, string, *bdaErr) {
	uid, base, uerr := s.sagemaker.smtsrUse(name, seq, usage)
	if uerr != nil {
		if uerr.notFound {
			return "", "", bdaNotFound("%s", uerr.msg)
		}
		return "", "", bdaConflict("%s", uerr.msg)
	}
	return uid, base, nil
}

// smtsrTokens reads a ModelInput's tokens.
func smtsrTokens(input map[string]any) ([]int, *bdaErr) {
	var out []int
	for _, chunk := range fcObjList(input["chunks"]) {
		items, _ := chunk["tokens"].([]any)
		for _, v := range items {
			f, ok := v.(float64)
			if !ok || f < 0 || f >= math.MaxInt32 {
				return nil, bdaInvalid("tokens must be non-negative 32-bit integers")
			}
			if len(out) >= smtsrMaxTokens {
				return nil, bdaInvalid("a request carries at most %d tokens", smtsrMaxTokens)
			}
			out = append(out, int(f))
		}
	}
	return out, nil
}

// smtsrOneOf returns the single member set in cfg.
func smtsrOneOf(cfg map[string]any, members ...string) (string, map[string]any, *bdaErr) {
	set, count := "", 0
	for _, m := range members {
		if _, ok := cfg[m]; ok {
			set, count = m, count+1
		}
	}
	if count != 1 {
		return "", nil, bdaError(http.StatusBadRequest, "ValidationException", "operationConfig must set exactly one of %s", strings.Join(members, ", "))
	}
	sub, _ := cfg[set].(map[string]any)
	if sub == nil {
		sub = map[string]any{}
	}
	return set, sub, nil
}

// smtsrHash is a deterministic value in [0, 1).
func smtsrHash(parts ...string) float64 {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return float64(binary.BigEndian.Uint32(sum[:4])) / float64(1<<32)
}

func (s *Server) smtsrExecuteTraining(in map[string]any) (map[string]any, *bdaErr) {
	kind, cfg, err := smtsrOneOf(fcObj(in, "operationConfig"), "forward", "forwardBackward", "optimizerStep", "saveWeights", "saveState", "loadState")
	if err != nil {
		return nil, err
	}
	var datums [][]int
	var trained int64
	if kind == "forward" || kind == "forwardBackward" {
		list := fcObjList(cfg["datumList"])
		if len(list) == 0 || len(list) > smtsrMaxDatums {
			return nil, bdaInvalid("datumList must hold between 1 and %d datums", smtsrMaxDatums)
		}
		for _, d := range list {
			toks, terr := smtsrTokens(fcObj(d, "modelInput"))
			if terr != nil {
				return nil, terr
			}
			if trained += int64(len(toks)); trained > smtsrMaxTokens {
				return nil, bdaInvalid("a request carries at most %d tokens", smtsrMaxTokens)
			}
			datums = append(datums, toks)
		}
	}
	name := fcStr(in, "trainingSessionName")
	token := fcStr(in, "clientToken")
	st := s.smTrainingSessionRuntime
	if known, _, lerr := s.smtsrSessionUID(name); lerr == nil {
		if id := st.byToken(known, token); id != "" {
			return map[string]any{"operationId": id}, nil
		}
	}
	seq, _ := fcNum(in, "sequenceNumber")
	if seq > math.MaxInt32 {
		return nil, bdaInvalid("sequenceNumber must be a 32-bit integer")
	}
	uid, _, err := s.smtsrUseSession(name, int64(seq), smtsrUsage{Training: trained})
	if err != nil {
		return nil, err
	}
	return st.train(uid, name, token, kind, cfg, datums, trained), nil
}

// byToken finds an operation a client token already started on a session.
func (st *smtsrStore) byToken(uid, token string) string {
	if token == "" {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.states[uid]; s != nil && s.ops[s.tokens[token]] != nil {
		return s.tokens[token]
	}
	return ""
}

func (st *smtsrStore) train(uid, name, token, kind string, cfg map[string]any, datums [][]int, trained int64) map[string]any {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.state(uid)
	group := uid[strings.LastIndex(uid, "|")+1:]
	op := &smtsrOp{status: smtsrStatusFirst, final: "Completed", tokens: trained}
	switch kind {
	case "forward", "forwardBackward":
		decay := 1 / (1 + 0.1*float64(s.steps))
		outputs := make([]any, 0, len(datums))
		total, count := 0.0, 0
		for di, toks := range datums {
			lp := make([]any, 0, len(toks))
			for i, t := range toks {
				v := -(0.5 + 2*smtsrHash(uid, strconv.Itoa(di), strconv.Itoa(i), strconv.Itoa(t))) * decay
				lp = append(lp, v)
				total -= v
				count++
			}
			outputs = append(outputs, map[string]any{"logprobs": map[string]any{"data": lp, "dtype": "float32", "shape": []any{len(toks)}}})
		}
		loss := total / float64(max(count, 1))
		if kind == "forwardBackward" {
			s.pending, s.pendingLoss = true, loss
		}
		res := map[string]any{"lossFnOutputType": fcStr(cfg, "lossFnName"), "lossFnOutputs": outputs,
			"metrics": map[string]any{"loss": loss, "num_tokens": float64(count)}, "tokenUsage": map[string]any{"trainingTokens": trained}}
		op.result = map[string]any{kind: res}
	case "optimizerStep":
		adam := fcObj(cfg, "adamParamsConfig")
		norm := 0.0
		if s.pending {
			norm = s.pendingLoss * 1.5
			if clip, ok := fcNum(adam, "gradClipNorm"); ok && clip > 0 && norm > clip {
				norm = clip
			}
			s.steps++
		}
		lr, _ := fcNum(adam, "learningRate")
		s.pending = false
		op.result = map[string]any{"optimizerStep": map[string]any{"metrics": map[string]any{"learning_rate": lr, "grad_norm": norm, "step": float64(s.steps)}}}
	case "saveWeights", "saveState":
		if len(s.saved) >= smtsrMaxSaved {
			op.final, op.errMsg = "Failed", fmt.Sprintf("a training session keeps at most %d saved model packages", smtsrMaxSaved)
			break
		}
		s.nextPackage++
		arn := sagemakerResourceARN("model-package", fmt.Sprintf("%s/%d", group, s.nextPackage))
		s.saved[arn], s.savedSteps[arn] = map[string]string{"saveWeights": "weights", "saveState": "state"}[kind], s.steps
		op.result = map[string]any{kind: map[string]any{"modelPackageArn": arn}}
	case "loadState":
		arn := fcStr(cfg, "modelPackageArn")
		if s.saved[arn] != "state" {
			op.final, op.errMsg = "Failed", fmt.Sprintf("model package %s is not a state saved by training session %s", arn, name)
			break
		}
		s.steps, s.pending = s.savedSteps[arn], false
		op.result = map[string]any{"loadState": map[string]any{}}
	}
	id := st.add(uid, op)
	if token != "" && len(s.tokens) < smtsrMaxSaved {
		s.tokens[token] = id
	}
	return map[string]any{"operationId": id}
}

// smtsrGenLen is how many tokens a sample generates.
const smtsrMaxSamples = 1000 // SampleConfig.numSamples max in the model

func smtsrGenLen(params map[string]any) int {
	maxTokens, _ := fcNum(params, "maxTokens")
	seed, _ := fcNum(params, "seed")
	return int(math.Min(maxTokens, 8+math.Mod(math.Abs(seed), 9)))
}

func (s *Server) smtsrExecuteSampling(in map[string]any) (map[string]any, *bdaErr) {
	kind, cfg, err := smtsrOneOf(fcObj(in, "operationConfig"), "sample", "computeLogprobs", "loadWeightsForSampling")
	if err != nil {
		return nil, err
	}
	var prompt []int
	usage := smtsrUsage{}
	if kind != "loadWeightsForSampling" {
		if prompt, err = smtsrTokens(fcObj(cfg, "prompt")); err != nil {
			return nil, err
		}
		usage.Prefill = int64(len(prompt))
	}
	if kind == "sample" {
		n, _ := fcNum(cfg, "numSamples")
		if k, _ := fcNum(cfg, "topkPromptLogprobs"); k > smtsrMaxTopK || k < 0 || int(k)*len(prompt) > smtsrMaxTokens {
			return nil, bdaInvalid("topkPromptLogprobs must be between 0 and %d, with at most %d values in all", smtsrMaxTopK, smtsrMaxTokens)
		}
		usage.Sample = int64(n) * int64(smtsrGenLen(fcObj(cfg, "samplingParams")))
	}
	name := fcStr(in, "trainingSessionName")
	uid, base, err := s.smtsrUseSession(name, 0, usage)
	if err != nil {
		return nil, err
	}
	return s.smTrainingSessionRuntime.sampleOp(uid, base, name, kind, cfg, prompt), nil
}

func (st *smtsrStore) sampleOp(uid, base, name, kind string, cfg map[string]any, prompt []int) map[string]any {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.state(uid)
	op := &smtsrOp{status: smtsrStatusFirst, final: "Completed"}
	weights := s.sampler
	if weights == "" {
		weights = base
	}
	if arn := fcStr(cfg, "modelPackageArn"); arn != "" {
		if s.saved[arn] == "" {
			op.final, op.errMsg = "Failed", fmt.Sprintf("model package %s was not saved by training session %s", arn, name)
		}
		weights = arn
	}
	promptKey := fmt.Sprint(prompt)
	logprobs := func() []any {
		out := make([]any, 0, len(prompt))
		for i, t := range prompt {
			out = append(out, -(0.1 + 3*smtsrHash(weights, "prompt", strconv.Itoa(i), strconv.Itoa(t))))
		}
		return out
	}
	switch {
	case op.final == "Failed":
	case kind == "loadWeightsForSampling":
		if s.saved[weights] == "" {
			op.final, op.errMsg = "Failed", fmt.Sprintf("model package %s was not saved by training session %s", weights, name)
			break
		}
		s.sampler = weights
		op.result = map[string]any{"loadWeightsForSampling": map[string]any{}}
	case kind == "computeLogprobs":
		op.result = map[string]any{"computeLogprobs": map[string]any{"logprobs": logprobs()}}
	default:
		params := fcObj(cfg, "samplingParams")
		n, _ := fcNum(cfg, "numSamples")
		temp, hasTemp := fcNum(params, "temperature")
		seed, _ := fcNum(params, "seed")
		length := smtsrGenLen(params)
		samples := 1
		if n > 1 { // the model allows 1-1000 samples
			samples = smtsrMaxSamples
			if n < smtsrMaxSamples {
				samples = int(n)
			}
		}
		seqs := make([]any, 0, samples)
		for i := 0; i < samples; i++ {
			variant := strconv.Itoa(i)
			if hasTemp && temp == 0 {
				variant = "greedy"
			}
			toks, lps := make([]any, 0, length), make([]any, 0, length)
			for j := 0; j < length; j++ {
				h := smtsrHash(weights, promptKey, fmt.Sprint(seed), variant, strconv.Itoa(j))
				toks = append(toks, int(h*smtsrVocabulary))
				lps = append(lps, -h)
			}
			seqs = append(seqs, map[string]any{"stopReason": "stop", "tokens": toks, "logprobs": lps,
				"tokenUsage": map[string]any{"prefill": len(prompt), "decode": length}})
		}
		res := map[string]any{"sequences": seqs}
		if fcBool(cfg, "includePromptLogprobs") {
			res["promptLogprobs"] = logprobs()
		}
		if k, _ := fcNum(cfg, "topkPromptLogprobs"); k > 0 {
			// Already validated against smtsrMaxTopK above; clamped again here so
			// the allocation size is visibly bounded.
			topk := smtsrMaxTopK
			if k < smtsrMaxTopK {
				topk = int(k)
			}
			top := make([]any, 0, len(prompt))
			for i := range prompt {
				row := make([]any, 0, topk)
				for j := 0; j < topk; j++ {
					h := smtsrHash(weights, "topk", strconv.Itoa(i), strconv.Itoa(j))
					row = append(row, map[string]any{"tokenId": int(h * smtsrVocabulary), "logprob": -float64(j) - h})
				}
				top = append(top, row)
			}
			res["topkPromptLogprobs"] = top
		}
		op.result = map[string]any{"sample": res}
	}
	return map[string]any{"operationId": st.add(uid, op)}
}

func (s *Server) smtsrGetResult(in map[string]any) (map[string]any, *bdaErr) {
	name := fcStr(in, "trainingSessionName")
	uid, _, err := s.smtsrSessionUID(name)
	if err != nil {
		return nil, err
	}
	return s.smTrainingSessionRuntime.result(uid, fcStr(in, "operationId"))
}

// smtsrSessionUID finds a session without admitting an operation.
func (s *Server) smtsrSessionUID(name string) (string, string, *bdaErr) {
	uid, base, ok := s.sagemaker.smtsrLookup(name)
	if !ok {
		return "", "", bdaNotFound("Training session %s does not exist.", name)
	}
	return uid, base, nil
}

// result moves an operation one step each time it is fetched:
// Pending -> InProgress -> Completed (or Failed).
func (st *smtsrStore) result(uid, id string) (map[string]any, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.states[uid]
	if s == nil || s.ops[id] == nil {
		return nil, bdaNotFound("operation %s does not exist", id)
	}
	op := s.ops[id]
	switch op.status {
	case smtsrStatusFirst:
		op.status = "InProgress"
	case "InProgress":
		op.status = op.final
	}
	out := map[string]any{"status": op.status}
	switch op.status {
	case "Completed":
		out["operationResult"] = op.result
		if op.tokens > 0 {
			out["tokenUsage"] = map[string]any{"trainingTokens": op.tokens}
		}
	case "Failed":
		out["errorDetails"] = op.errMsg
	}
	// Conform (in the caller) copies the result; marshal here so the stored
	// result is not read after the lock is released.
	raw, _ := json.Marshal(out)
	copied := map[string]any{}
	_ = json.Unmarshal(raw, &copied)
	return copied, nil
}

// smtsrSampleBlob answers SampleTrainingSession and its streaming variant:
// a deterministic completion of the request body from the session's (or the
// named model package's) weights.
func (s *Server) smtsrSampleBlob(w http.ResponseWriter, req *bdaRESTRequest, stream bool) *bdaErr {
	name := fcStr(req.in, "trainingSessionName")
	uid, base, err := s.smtsrUseSession(name, 0, smtsrUsage{})
	if err != nil {
		return err
	}
	weights := base
	if arn := fcStr(req.in, "modelPackageArn"); arn != "" {
		if !s.smTrainingSessionRuntime.hasSaved(uid, arn) {
			return bdaNotFound("model package %s was not saved by training session %s", arn, name)
		}
		weights = arn
	}
	text := smjrGenerate(weights, req.raw, 32)
	usage := smtsrUsage{Prefill: int64(len(strings.Fields(string(req.raw)))), Sample: int64(len(strings.Fields(text)))}
	if _, _, err := s.smtsrUseSession(name, 0, usage); err != nil {
		return err
	}
	if stream {
		smjrStream(w, text)
		return nil
	}
	body, _ := json.Marshal(smjrCompletion(weights, name, text))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return nil
}

func (st *smtsrStore) hasSaved(uid, arn string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.states[uid]
	return s != nil && s.saved[arn] != ""
}
