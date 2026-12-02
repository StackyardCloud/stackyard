package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Bedrock Data Automation libraries hold vocabulary entities (phrases audio
// transcription should recognise). Entities change only through ingestion
// jobs, whose input is inline or a JSON object in S3 shaped like the inline
// payload, and whose report goes to S3. A job's changes apply when it is
// created; it reads IN_PROGRESS until it is first fetched, then its outcome.

const (
	bdaMaxLibraries     = 100
	bdaMaxJobsPerLib    = 200
	bdaMaxEntitiesPerLb = 1000
	bdaMaxPhrases       = 500
	bdaMaxPayloadBytes  = 1 << 20
)

type bdaEntity struct {
	id, description, language string
	phrases                   []any
	modified                  time.Time
}

type bdaIngestionJob struct {
	arn, entityType, operation, outputURI string
	created, completed                    time.Time
	status, final, errType, errMsg        string
}

type bdaLibrary struct {
	arn, name, description string
	created                time.Time
	kmsKey                 string
	kmsContext             map[string]any
	entities               map[string]*bdaEntity
	jobs                   []*bdaIngestionJob
}

func (st *bdaStore) library(arn string) (*bdaLibrary, *bdaErr) {
	if lib := st.libraries[arn]; lib != nil {
		return lib, nil
	}
	return nil, bdaNotFound("library %s does not exist", arn)
}

func (st *bdaStore) ingestionJob(arn string) *bdaIngestionJob {
	for _, lib := range st.libraries {
		for _, j := range lib.jobs {
			if j.arn == arn {
				return j
			}
		}
	}
	return nil
}

func bdaCreateLibrary(st *bdaStore, in map[string]any, now time.Time) (map[string]any, *bdaErr) {
	key, prior := st.bdaToken("CreateDataAutomationLibrary", in)
	if lib := st.libraries[prior]; lib != nil {
		return map[string]any{"libraryArn": lib.arn, "status": "ACTIVE"}, nil
	}
	name := fcStr(in, "libraryName")
	for _, lib := range st.libraries {
		if lib.name == name {
			return nil, bdaConflict("a library named %s already exists", name)
		}
	}
	if len(st.libraries) >= bdaMaxLibraries {
		return nil, bdaQuota("Stackyard keeps at most %d libraries", bdaMaxLibraries)
	}
	lib := &bdaLibrary{arn: bdaARN(bdaKindLibrary, bdaNewID()), name: name, description: fcStr(in, "libraryDescription"),
		created: now, entities: map[string]*bdaEntity{}}
	if enc := fcObj(in, "encryptionConfiguration"); enc != nil {
		lib.kmsKey, lib.kmsContext = fcStr(enc, "kmsKeyId"), fcObj(enc, "kmsEncryptionContext")
	}
	if err := st.setTags(lib.arn, in); err != nil {
		return nil, err
	}
	st.libraries[lib.arn] = lib
	st.rememberToken(key, lib.arn)
	return map[string]any{"libraryArn": lib.arn, "status": "ACTIVE"}, nil
}

func bdaGetLibrary(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"libraryArn": lib.arn, "libraryName": lib.name, "creationTime": bdaEpoch(lib.created), "status": "ACTIVE"}
	if lib.description != "" {
		out["libraryDescription"] = lib.description
	}
	if len(lib.entities) > 0 {
		meta, _ := json.Marshal(map[string]any{"entityCount": len(lib.entities)})
		out["entityTypes"] = []any{map[string]any{"entityType": "VOCABULARY", "entityMetadata": string(meta)}}
	}
	if lib.kmsKey != "" {
		out["kmsKeyId"] = lib.kmsKey
		if lib.kmsContext != nil {
			out["kmsEncryptionContext"] = lib.kmsContext
		}
	}
	return map[string]any{"library": out}, nil
}

func bdaUpdateLibrary(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	if d, ok := in["libraryDescription"].(string); ok {
		lib.description = d
	}
	return map[string]any{"libraryArn": lib.arn, "status": "ACTIVE"}, nil
}

func bdaDeleteLibrary(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	for _, p := range st.projects {
		for _, ps := range p.stages {
			if bdaProjectUses(ps.config, nil, map[string]any{"libraryArn": lib.arn}) {
				return nil, bdaConflict("library %s is used by project %s", lib.arn, p.arn)
			}
		}
	}
	for _, e := range lib.entities {
		_ = st.charge(-e.size())
	}
	delete(st.libraries, lib.arn)
	delete(st.tags, lib.arn)
	for _, j := range lib.jobs {
		delete(st.tags, j.arn)
	}
	return map[string]any{"libraryArn": lib.arn, "status": "DELETING"}, nil
}

func bdaListLibraries(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	var only map[string]bool
	if pf := fcObj(in, "projectFilter"); pf != nil {
		p := st.projects[fcStr(pf, "projectArn")]
		if p == nil {
			return nil, bdaInvalid("project %s does not exist", fcStr(pf, "projectArn"))
		}
		only = map[string]bool{}
		if ps := p.stages[bdaPickStage(p.stages, fcStr(pf, "projectStage"))]; ps != nil {
			for _, l := range fcObjList(fcObj(ps.config, "dataAutomationLibraryConfiguration")["libraries"]) {
				only[fcStr(l, "libraryArn")] = true
			}
		}
	}
	libs := make([]*bdaLibrary, 0, len(st.libraries))
	for _, lib := range st.libraries {
		if only == nil || only[lib.arn] {
			libs = append(libs, lib)
		}
	}
	sort.Slice(libs, func(i, j int) bool {
		if !libs[i].created.Equal(libs[j].created) {
			return libs[i].created.Before(libs[j].created)
		}
		return libs[i].arn < libs[j].arn
	})
	start, end, next, err := bdaPage(len(libs), in)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, lib := range libs[start:end] {
		items = append(items, map[string]any{"libraryArn": lib.arn, "libraryName": lib.name, "creationTime": bdaEpoch(lib.created)})
	}
	return map[string]any{"libraries": items, "nextToken": next}, nil
}

func (e *bdaEntity) size() int {
	if e == nil {
		return 0
	}
	n := len(e.description)
	for _, p := range fcObjList(e.phrases) {
		n += len(fcStr(p, "text")) + len(fcStr(p, "displayAsText"))
	}
	return n
}

func (e *bdaEntity) vocabulary(full bool) map[string]any {
	v := map[string]any{"entityId": e.id, "language": e.language, "lastModifiedTime": bdaEpoch(e.modified)}
	if e.description != "" {
		v["description"] = e.description
	}
	if full {
		v["phrases"] = e.phrases
	} else {
		v["numOfPhrases"] = len(e.phrases)
	}
	return v
}

func bdaGetEntity(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	e := lib.entities[fcStr(in, "entityId")]
	if e == nil {
		return nil, bdaNotFound("entity %s does not exist in library %s", fcStr(in, "entityId"), lib.arn)
	}
	return map[string]any{"entity": map[string]any{"vocabulary": e.vocabulary(true)}}, nil
}

func bdaListEntities(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(lib.entities))
	for id := range lib.entities {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	start, end, next, perr := bdaPage(len(ids), in)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	for _, id := range ids[start:end] {
		items = append(items, map[string]any{"vocabulary": lib.entities[id].vocabulary(false)})
	}
	return map[string]any{"entities": items, "nextToken": next}, nil
}

func (j *bdaIngestionJob) view(summary bool) map[string]any {
	out := map[string]any{"jobArn": j.arn, "jobStatus": j.status, "entityType": j.entityType,
		"operationType": j.operation, "creationTime": bdaEpoch(j.created)}
	if !j.completed.IsZero() && j.status != "IN_PROGRESS" {
		out["completionTime"] = bdaEpoch(j.completed)
	}
	if summary {
		return out
	}
	out["outputConfiguration"] = map[string]any{"s3Uri": j.outputURI}
	if j.status != "IN_PROGRESS" && j.errMsg != "" {
		out["errorMessage"], out["errorType"] = j.errMsg, j.errType
	}
	return out
}

func (lib *bdaLibrary) job(arn string) (*bdaIngestionJob, *bdaErr) {
	for _, j := range lib.jobs {
		if j.arn == arn {
			return j, nil
		}
	}
	return nil, bdaNotFound("ingestion job %s does not exist in library %s", arn, lib.arn)
}

func bdaGetIngestionJob(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	j, err := lib.job(fcStr(in, "jobArn"))
	if err != nil {
		return nil, err
	}
	j.status = j.final // settles the first time it is fetched
	return map[string]any{"job": j.view(false)}, nil
}

func bdaListIngestionJobs(st *bdaStore, in map[string]any, _ time.Time) (map[string]any, *bdaErr) {
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, err
	}
	start, end, next, perr := bdaPage(len(lib.jobs), in)
	if perr != nil {
		return nil, perr
	}
	items := []any{}
	for _, j := range lib.jobs[start:end] {
		items = append(items, j.view(true))
	}
	return map[string]any{"jobs": items, "nextToken": next}, nil
}

// bdaIngestionPlan is what an ingestion job learned before taking the lock.
type bdaIngestionPlan struct {
	payload map[string]any // the inline payload or the S3 one, validated
	failure string         // why the job fails without changing anything
	report  bdaWrite       // where its report goes
}

func (s *Server) bdaInvokeIngestion(in map[string]any) ([]byte, *bdaErr) {
	input := fcObj(in, "inputConfiguration")
	obj, inline := fcObj(input, "s3Object"), fcObj(input, "inlinePayload")
	if (obj == nil) == (inline == nil) {
		return nil, bdaInvalid("inputConfiguration needs exactly one of s3Object and inlinePayload")
	}
	id := bdaNewID()
	plan := bdaIngestionPlan{payload: inline}
	if obj != nil {
		plan.payload, plan.failure = s.bdaReadPayload(s3CallerIn(in), obj)
	}
	bucket, key, err := bdaJoinKey(fcStr(fcObj(in, "outputConfiguration"), "s3Uri"), id+"/ingestion_report.json")
	if err != nil {
		return nil, bdaInvalid("%s", err.Error())
	}
	plan.report = bdaWrite{bucket: bucket, key: key, contentType: "application/json"}
	if plan.failure == "" {
		plan.failure = s.bdaAuthorizeWrites(s3CallerIn(in), []bdaWrite{plan.report})
	}
	body, write, berr := s.bedrockDataAutomation.ingest(id, in, &plan)
	if berr != nil {
		return nil, berr
	}
	if write {
		s.bdaPutAll([]bdaWrite{plan.report})
	}
	return body, nil
}

// bdaReadPayload reads an ingestion payload object and checks its shape.
func (s *Server) bdaReadPayload(c s3Caller, obj map[string]any) (map[string]any, string) {
	raw, _, err := s.bdaReadObject(c, fcStr(obj, "s3Uri"), fcStr(obj, "version"), bdaMaxPayloadBytes)
	if err != nil {
		return nil, err.Error()
	}
	payload := map[string]any{}
	if json.Unmarshal(raw, &payload) != nil {
		return nil, "the input object is not a JSON object"
	}
	m := awsmodels.BedrockDataAutomationModel()
	if problems := m.Validate("InlinePayload", payload); len(problems) > 0 {
		return nil, "the input object is not a valid payload: " + problems[0]
	}
	out, _ := m.Conform("InlinePayload", payload).(map[string]any)
	return out, ""
}

// ingest records an ingestion job and applies it; it reports whether the
// report should be written.
func (st *bdaStore) ingest(id string, in map[string]any, plan *bdaIngestionPlan) ([]byte, bool, *bdaErr) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	lib, err := st.library(fcStr(in, "libraryArn"))
	if err != nil {
		return nil, false, err
	}
	const op = "InvokeDataAutomationLibraryIngestionJob"
	key, prior := st.bdaToken(op, in)
	if prior != "" {
		if _, jerr := lib.job(prior); jerr == nil {
			return bdaMarshal(op, map[string]any{"jobArn": prior}), false, nil
		}
	}
	if len(lib.jobs) >= bdaMaxJobsPerLib {
		return nil, false, bdaQuota("a library keeps at most %d ingestion jobs", bdaMaxJobsPerLib)
	}
	operation := fcStr(in, "operationType")
	if plan.failure == "" && plan.payload != nil {
		_, ups := plan.payload["upsertEntitiesInfo"]
		_, dels := plan.payload["deleteEntitiesInfo"]
		if (operation == "UPSERT" && (!ups || dels)) || (operation == "DELETE" && (!dels || ups)) {
			if fcObj(fcObj(in, "inputConfiguration"), "inlinePayload") != nil {
				return nil, false, bdaInvalid("an %s job needs exactly the %s payload", operation,
					map[string]string{"UPSERT": "upsertEntitiesInfo", "DELETE": "deleteEntitiesInfo"}[operation])
			}
			plan.failure = "the input object does not hold a " + operation + " payload"
		}
	}
	j := &bdaIngestionJob{arn: bdaARN(bdaKindIngestion, id), entityType: fcStr(in, "entityType"), operation: operation,
		outputURI: plan.report.uri(), created: now, completed: now, status: "IN_PROGRESS"}
	if err := st.setTags(j.arn, in); err != nil {
		return nil, false, err
	}
	if plan.failure != "" {
		j.final, j.errType, j.errMsg = "FAILED", "ClientError", plan.failure
	} else {
		report := lib.apply(st, operation, plan.payload, now)
		j.final = "COMPLETED"
		if failed, _ := report["failed"].([]any); len(failed) > 0 {
			j.final, j.errType, j.errMsg = "COMPLETED_WITH_ERRORS", "ClientError", fmt.Sprintf("%d entities were not processed", len(failed))
		}
		report["jobArn"], report["jobStatus"] = j.arn, j.final
		plan.report.body, _ = json.MarshalIndent(report, "", "  ")
	}
	lib.jobs = append(lib.jobs, j)
	st.rememberToken(key, j.arn)
	return bdaMarshal(op, map[string]any{"jobArn": j.arn}), plan.failure == "", nil
}

// apply upserts or deletes vocabulary entities and reports per entity.
func (lib *bdaLibrary) apply(st *bdaStore, operation string, payload map[string]any, now time.Time) map[string]any {
	var done, failed []any
	fail := func(id, reason string) { failed = append(failed, map[string]any{"entityId": id, "reason": reason}) }
	if operation == "DELETE" {
		for _, id := range fcStrs(fcObj(payload, "deleteEntitiesInfo"), "entityIds") {
			if lib.entities[id] == nil {
				fail(id, "entity does not exist")
				continue
			}
			_ = st.charge(-lib.entities[id].size())
			delete(lib.entities, id)
			done = append(done, id)
		}
	} else {
		for _, info := range fcObjList(payload["upsertEntitiesInfo"]) {
			v := fcObj(info, "vocabulary")
			id := fcStr(v, "entityId")
			if id == "" {
				id = bdaNewID()
			}
			phrases, _ := v["phrases"].([]any)
			switch {
			case v == nil:
				fail(id, "only vocabulary entities are supported")
			case len(phrases) > bdaMaxPhrases:
				fail(id, fmt.Sprintf("an entity holds at most %d phrases", bdaMaxPhrases))
			case lib.entities[id] == nil && len(lib.entities) >= bdaMaxEntitiesPerLb:
				fail(id, fmt.Sprintf("a library holds at most %d entities", bdaMaxEntitiesPerLb))
			default:
				e := &bdaEntity{id: id, description: fcStr(v, "description"), language: fcStr(v, "language"), phrases: phrases, modified: now}
				if err := st.charge(e.size() - lib.entities[id].size()); err != nil {
					fail(id, err.msg)
					continue
				}
				lib.entities[id] = e
				done = append(done, id)
			}
		}
	}
	if done == nil {
		done = []any{}
	}
	if failed == nil {
		failed = []any{}
	}
	return map[string]any{"operationType": operation, "succeeded": done, "failed": failed}
}
