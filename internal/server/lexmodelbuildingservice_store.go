package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Lex V1 state. Bots, intents and slot types each keep $LATEST plus the
// numbered versions Create*Version snapshots from it. Records are
// map[string]any built from conformed input plus server fields (internal
// ones start with "_", which no output shape has); a stored record is never
// mutated: updates store a new map (copy-on-write), so handlers may shape
// output from records after the lock is released.

const (
	lexm1Latest        = "$LATEST"
	lexm1MaxBots       = 100
	lexm1MaxIntents    = 1000
	lexm1MaxSlotTypes  = 500
	lexm1MaxVersions   = 100
	lexm1MaxAliases    = 50
	lexm1MaxChannels   = 10
	lexm1MaxTags       = 200
	lexm1MaxImports    = 200
	lexm1MaxExports    = 100
	lexm1MaxMigrations = 200
	lexm1MaxUtterances = 5000
	lexm1DefaultDelay  = 500 * time.Millisecond
)

type lexm1Versioned struct {
	versions map[string]map[string]any // "$LATEST", "1", "2", ...
	next     int                       // next version number; numbers are never reused
}

type lexm1Utterance struct {
	bot, version, user, text string
	detected                 bool
	at                       time.Time
}

type lexm1Store struct {
	mu    sync.Mutex
	delay time.Duration // how long builds, imports, exports, migrations and channels take

	bots, intents, slotTypes map[string]*lexm1Versioned
	aliases                  map[string]map[string]map[string]any    // bot -> alias -> record
	channels                 map[[2]string]map[string]map[string]any // {bot, alias} -> channel -> record
	tags                     map[string]map[string]string            // arn -> tags
	imports                  map[string]map[string]any               // importId -> record
	exports                  map[string]*lexm1Export                 // resource key -> export
	downloads                map[string]*lexm1Export                 // token -> export
	migrations               map[string]map[string]any               // migrationId -> record
	utterances               []lexm1Utterance
}

func newLexModelsV1Store() *lexm1Store {
	return &lexm1Store{
		delay:      lexm1DefaultDelay,
		bots:       map[string]*lexm1Versioned{},
		intents:    map[string]*lexm1Versioned{},
		slotTypes:  map[string]*lexm1Versioned{},
		aliases:    map[string]map[string]map[string]any{},
		channels:   map[[2]string]map[string]map[string]any{},
		tags:       map[string]map[string]string{},
		imports:    map[string]map[string]any{},
		exports:    map[string]*lexm1Export{},
		downloads:  map[string]*lexm1Export{},
		migrations: map[string]map[string]any{},
	}
}

func (st *lexm1Store) hasBot(name string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.bots[name] != nil
}

func (st *lexm1Store) hasImport(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.imports[id] != nil
}

// lexm1Checksum is a digest of a record's content (dates, version, status
// and checksum excluded), so an unchanged $LATEST keeps its checksum.
func lexm1Checksum(rec map[string]any) string {
	content := map[string]any{}
	for k, v := range rec {
		switch k {
		case "checksum", "version", "createdDate", "lastUpdatedDate", "status", "failureReason", "_readyAt":
		default:
			content[k] = v
		}
	}
	raw, _ := json.Marshal(content)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// lexm1Content copies the caller-settable members of a Put* request.
func lexm1Content(in map[string]any) map[string]any {
	rec := lexm1Clone(in)
	for _, k := range []string{"checksum", "createVersion", "processBehavior", "tags"} {
		delete(rec, k)
	}
	return rec
}

// putLatestLocked stores rec as $LATEST of name in kind, enforcing the
// checksum rules: none for a new resource, the current one for an update.
func (st *lexm1Store) putLatestLocked(kind map[string]*lexm1Versioned, max int, what, name, checksum string, rec map[string]any, now time.Time) (*lexm1Versioned, *lexm1Err) {
	v := kind[name]
	if v == nil {
		if checksum != "" {
			return nil, lexm1Precondition("%s %s does not exist, so no checksum may be given", what, name)
		}
		if len(kind) >= max {
			return nil, lexm1Limit("at most %d %ss", max, what)
		}
		v = &lexm1Versioned{versions: map[string]map[string]any{}, next: 1}
		rec["createdDate"] = lexm1Epoch(now)
	} else {
		latest := v.versions[lexm1Latest]
		if checksum != lexm1Str(latest, "checksum") {
			return nil, lexm1Precondition("checksum does not match the $LATEST version of %s %s", what, name)
		}
		rec["createdDate"] = latest["createdDate"]
	}
	rec["name"] = name
	rec["version"] = lexm1Latest
	rec["lastUpdatedDate"] = lexm1Epoch(now)
	rec["checksum"] = lexm1Checksum(rec)
	v.versions[lexm1Latest] = rec
	kind[name] = v
	return v, nil
}

// newVersionLocked snapshots $LATEST as the next numbered version, or
// returns the newest version when $LATEST has not changed since.
func newVersionLocked(v *lexm1Versioned, checksum string, now time.Time) (map[string]any, *lexm1Err) {
	latest := v.versions[lexm1Latest]
	if checksum != "" && checksum != lexm1Str(latest, "checksum") {
		return nil, lexm1Precondition("checksum does not match the $LATEST version")
	}
	if last := v.versions[strconv.Itoa(v.next-1)]; last != nil && lexm1Str(last, "checksum") == lexm1Str(latest, "checksum") {
		return last, nil
	}
	if len(v.versions) > lexm1MaxVersions {
		return nil, lexm1Limit("at most %d versions", lexm1MaxVersions)
	}
	rec := lexm1Clone(latest)
	rec["version"] = strconv.Itoa(v.next)
	rec["createdDate"] = lexm1Epoch(now)
	rec["lastUpdatedDate"] = lexm1Epoch(now)
	v.versions[strconv.Itoa(v.next)] = rec
	v.next++
	return rec, nil
}

// versionOrder lists version keys: numbered ones ascending, then $LATEST.
func versionOrder(v *lexm1Versioned) []string {
	keys := make([]string, 0, len(v.versions))
	for k := range v.versions {
		if k != lexm1Latest {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, _ := strconv.Atoi(keys[i])
		b, _ := strconv.Atoi(keys[j])
		return a < b
	})
	return append([]string{lexm1Latest}, keys...)
}

// settleBotLocked moves a finished build from BUILDING to READY.
func (st *lexm1Store) settleBotLocked(name, version string, now time.Time) map[string]any {
	v := st.bots[name]
	if v == nil {
		return nil
	}
	rec := v.versions[version]
	if rec == nil || lexm1Str(rec, "status") != "BUILDING" {
		return rec
	}
	if at, _ := rec["_readyAt"].(float64); at <= lexm1Epoch(now) {
		rec = lexm1Clone(rec)
		rec["status"] = "READY"
		v.versions[version] = rec
	}
	return rec
}

// lexm1Metadata lists $LATEST (or every version of one resource) for the
// Get*s / Get*Versions operations.
func (st *lexm1Store) metadataLocked(kind map[string]*lexm1Versioned, name, contains string, bots bool, now time.Time) []any {
	var out []any
	add := func(n, ver string) {
		rec := kind[n].versions[ver]
		if bots {
			rec = st.settleBotLocked(n, ver, now)
		}
		out = append(out, rec)
	}
	if name != "" {
		for _, ver := range versionOrder(kind[name]) {
			add(name, ver)
		}
		return out
	}
	for _, n := range lexm1SortedKeys(kind) {
		if lexm1Contains(n, contains) {
			add(n, lexm1Latest)
		}
	}
	return out
}

func lexm1Paged(in map[string]any, key string, items []any) (map[string]any, *lexm1Err) {
	start, end, next, e := lexm1Page(in, len(items), 10)
	if e != nil {
		return nil, e
	}
	out := map[string]any{key: append([]any{}, items[start:end]...)}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// tagsOnCreateLocked stores tags given when a resource is created.
func (st *lexm1Store) tagsOnCreateLocked(arn string, tags []any) *lexm1Err {
	if len(tags) == 0 {
		return nil
	}
	merged, e := lexm1MergeTags(nil, tags)
	if e != nil {
		return e
	}
	st.tags[arn] = merged
	return nil
}

func lexm1MergeTags(current map[string]string, add []any) (map[string]string, *lexm1Err) {
	out := make(map[string]string, len(current)+len(add))
	for k, v := range current {
		out[k] = v
	}
	for _, item := range add {
		tag, _ := item.(map[string]any)
		key := lexm1Str(tag, "key")
		if len(key) >= 4 && key[:4] == "aws:" {
			return nil, lexm1BadRequest("tag keys may not start with aws:")
		}
		out[key] = lexm1Str(tag, "value")
	}
	if len(out) > lexm1MaxTags {
		return nil, lexm1BadRequest("a resource takes at most %d tags", lexm1MaxTags)
	}
	return out, nil
}

func lexm1TagList(tags map[string]string) []any {
	out := make([]any, 0, len(tags))
	for _, k := range lexm1SortedKeys(tags) {
		out = append(out, map[string]any{"key": k, "value": tags[k]})
	}
	return out
}
