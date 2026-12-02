package server

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// SageMaker Job Runtime (job-runtime.sagemaker, REST JSON, signed
// "sagemaker"): rollouts of AgentRFT and AgentRFTEvaluation jobs created
// with the SageMaker control plane's CreateJob (sagemaker_jobs.go). Sample
// opens a trajectory and returns a deterministic completion, UpdateReward
// records rewards and CompleteRollout closes it. The router claims only this
// model's four paths, without an X-Amz-Target, so SageMaker, SageMaker
// Runtime and the other sagemaker-signed data planes keep their traffic.
// The SageMaker store is consulted with this store's lock released.

const (
	smjrHost          = "job-runtime.sagemaker."
	smjrMaxBody       = 1 << 20
	smjrMaxTrajs      = 20000
	smjrMaxTrajPerJob = 5000
	smjrMaxRewards    = 1000
	// smjrMaxStored bounds rewards and client tokens kept across trajectories.
	smjrMaxStored = 200000
)

type smjrTrajectory struct {
	status       string // active, ready or failed
	samples      int
	rewards      []float64
	rewardTokens map[string]bool
}

type smjrStore struct {
	mu     sync.Mutex
	trajs  map[string]*smjrTrajectory // job uid + "\x00" + trajectory ID
	perJob map[string]int
	stored int // rewards plus client tokens kept
}

func newSageMakerJobRuntimeStore() *smjrStore {
	return &smjrStore{trajs: map[string]*smjrTrajectory{}, perJob: map[string]int{}}
}

func smjrClaims(r *http.Request) (bdaRESTOp, map[string]string, bool) {
	if !sagemakerDataPlaneClaims(r, smjrHost) {
		return bdaRESTOp{}, nil, false
	}
	return bdaRoute(smjrOperations, r.Method, rawRequestPath(r))
}

func (s *Server) handleSageMakerJobRuntimeRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	op, params, ok := smjrClaims(r)
	if !ok {
		return false
	}
	payload := ""
	if strings.HasPrefix(op.Name, "Sample") {
		payload = "Body"
	}
	req, derr := s.bdaDecodeREST(r, awsmodels.SageMakerJobRuntimeModel(), op, params, smjrMaxBody, "sagemaker", payload)
	if derr != nil {
		respondBDAError(w, derr)
		return true
	}
	arn := fcStr(req.in, "JobArn")
	job, found := s.sagemaker.smjrJobByARN(arn)
	switch {
	case !found:
		derr = bdaNotFound("job %s does not exist", arn)
	case !smjrRollout(job.category):
		derr = bdaInvalid("job %s is a %s job; rollouts belong to AgentRFT and AgentRFTEvaluation jobs", arn, job.category)
	case job.status != smjrStatusInProg && op.Name != "CompleteRollout":
		derr = bdaInvalid("job %s is %s", arn, job.status)
	}
	if derr != nil {
		respondBDAError(w, derr)
		return true
	}
	st := s.sageMakerJobRuntime
	traj := fcStr(req.in, "TrajectoryId")
	switch op.Name {
	case "Sample", "SampleWithResponseStream":
		text, err := st.sample(job.uid, traj, req.raw)
		if err != nil {
			respondBDAError(w, err)
			return true
		}
		if op.Name == "Sample" {
			body, _ := json.Marshal(smjrCompletion(arn, traj, text))
			respondBDAJSON(w, http.StatusOK, body)
			return true
		}
		smjrStream(w, text)
	case "UpdateReward":
		rewards, _ := req.in["Rewards"].([]any)
		if err := st.reward(job.uid, traj, fcStr(req.in, "ClientToken"), rewards); err != nil {
			respondBDAError(w, err)
			return true
		}
		respondBDAJSON(w, http.StatusOK, []byte("{}"))
	case "CompleteRollout":
		status := fcStr(req.in, "Status")
		if status == "" {
			status = "ready"
		}
		if err := st.complete(job.uid, traj, status); err != nil {
			respondBDAError(w, err)
			return true
		}
		respondBDAJSON(w, http.StatusOK, []byte("{}"))
	}
	return true
}

func (st *smjrStore) sample(uid, traj string, body []byte) (string, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	key := uid + "\x00" + traj
	t := st.trajs[key]
	if t == nil {
		if len(st.trajs) >= smjrMaxTrajs || st.perJob[uid] >= smjrMaxTrajPerJob {
			return "", bdaQuota("Stackyard keeps at most %d trajectories per job", smjrMaxTrajPerJob)
		}
		t = &smjrTrajectory{status: "active", rewardTokens: map[string]bool{}}
		st.trajs[key] = t
		st.perJob[uid]++
	}
	if t.status != "active" {
		return "", bdaInvalid("trajectory %s is already complete", traj)
	}
	t.samples++
	return smjrGenerate(key+"\x00"+strconv.Itoa(t.samples), body, 24), nil
}

func (st *smjrStore) reward(uid, traj, token string, rewards []any) *bdaErr {
	st.mu.Lock()
	defer st.mu.Unlock()
	t := st.trajs[uid+"\x00"+traj]
	if t == nil {
		return bdaNotFound("trajectory %s has no samples", traj)
	}
	if token != "" && t.rewardTokens[token] {
		return nil // a retry of a recorded update
	}
	if t.status != "active" {
		return bdaConflict("trajectory %s is already complete", traj)
	}
	if len(t.rewards)+len(rewards) > smjrMaxRewards || st.stored+len(rewards)+1 > smjrMaxStored {
		return bdaQuota("a trajectory holds at most %d rewards", smjrMaxRewards)
	}
	if len(token) > 256 {
		return bdaError(http.StatusBadRequest, "ValidationException", "ClientToken must be at most 256 characters")
	}
	for _, v := range rewards {
		f, ok := v.(float64)
		if !ok {
			return bdaError(http.StatusBadRequest, "ValidationException", "Rewards must be numbers")
		}
		t.rewards = append(t.rewards, f)
		st.stored++
	}
	if token != "" && len(t.rewardTokens) < smjrMaxRewards {
		t.rewardTokens[token] = true
		st.stored++
	}
	return nil
}

func (st *smjrStore) complete(uid, traj, status string) *bdaErr {
	st.mu.Lock()
	defer st.mu.Unlock()
	t := st.trajs[uid+"\x00"+traj]
	if t == nil {
		return bdaNotFound("trajectory %s has no samples", traj)
	}
	if t.status == status {
		return nil
	}
	if t.status != "active" {
		return bdaConflict("trajectory %s is already %s", traj, t.status)
	}
	t.status = status
	return nil
}

// smjrWords is the vocabulary of generated completions.
var smjrWords = strings.Fields(`the a model policy reward step action observe plan tool call result answer check value
state agent next try search read write compute verify return done good improve consider option choose`)

// smjrGenerate deterministically produces n words from seed and the request.
func smjrGenerate(seed string, body []byte, n int) string {
	h := sha256.New()
	h.Write([]byte(seed))
	h.Write([]byte{0})
	h.Write(body)
	sum := h.Sum(nil)
	words := make([]string, 0, n)
	for i := 0; i < n; i++ {
		if i > 0 && i%8 == 0 {
			next := sha256.Sum256(sum)
			sum = next[:]
		}
		words = append(words, smjrWords[int(binary.BigEndian.Uint32(sum[(i%8)*4:]))%len(smjrWords)])
	}
	return strings.Join(words, " ") + "."
}

func smjrCompletion(model, id, text string) map[string]any {
	return map[string]any{"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text},
			"finish_reason": "stop"}},
		"usage": map[string]any{"completion_tokens": len(strings.Fields(text))}}
}

// smjrStream writes text as server-sent events, one word per event.
func smjrStream(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, word := range strings.Fields(text) {
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": word + " "}}}})
		_, _ = w.Write([]byte("data: " + string(chunk) + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}
