package server

import (
	"encoding/base64"
	"net/http"
	"sort"
	"time"
)

// Brand profiles, their attributes and the SMS Voice v2 registrations made
// from them.

const eumMaxAttachment = 5 << 20

func (st *eumStore) brandLocked(idOrArn string) *eumBrand {
	return st.brands[s3fLastSegment(idOrArn, "brand-profile/")]
}

func (st *eumStore) brand(idOrArn string) (*eumBrand, *slrErr) {
	b := st.brandLocked(idOrArn)
	if b == nil {
		return nil, eumNotFound("BrandProfile", idOrArn)
	}
	return b, nil
}

func (st *eumStore) nameTaken(name, except string) bool {
	for _, b := range st.brands {
		if b.name == name && b.id != except {
			return true
		}
	}
	return false
}

func (b *eumBrand) describe() map[string]any {
	return map[string]any{"brandProfileId": b.id, "brandProfileArn": b.arn, "brandProfileName": b.name, "status": "ACTIVE",
		"deletionProtectionEnabled": b.protect, "createdAt": slrEpoch(b.created), "updatedAt": slrEpoch(b.updated)}
}

// newBrandLocked adds a brand profile; callers hold st.mu.
func (st *eumStore) newBrandLocked(name, token string, protect bool, tags []eumTag) (*eumBrand, *slrErr) {
	if st.nameTaken(name, "") {
		return nil, eumConflict("BrandProfile", name, "a brand profile named %s already exists", name)
	}
	if len(st.brands) >= eumMaxBrands {
		return nil, eumQuota("at most %d brand profiles can exist", eumMaxBrands)
	}
	id := "bp-" + slrHex(16)
	now := time.Now().UTC()
	b := &eumBrand{id: id, arn: "arn:aws:end-user-messaging:" + eumRegion + ":" + eumAccount + ":brand-profile/" + id, name: name, token: token,
		protect: protect, created: now, updated: now, attrs: map[string]*eumAttr{}, tags: tags}
	st.brands[id] = b
	return b, nil
}

func (s *Server) eumCreateBrandProfile(c slrCall) (map[string]any, *slrErr) {
	tags, err := eumParseTags(slrList(c.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	token := slrStr(c.in, "clientToken")
	if out := st.remembered(c.op, token); out != nil {
		return out, nil
	}
	b, err := st.newBrandLocked(slrStr(c.in, "brandProfileName"), token, slrBool(c.in, "deletionProtectionEnabled"), tags)
	if err != nil {
		return nil, err
	}
	out := b.describe()
	out["attributesCreated"] = 0
	st.remember(c.op, token, out)
	return out, nil
}

func (s *Server) eumGetBrandProfile(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	return b.describe(), nil
}

func (s *Server) eumUpdateBrandProfile(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	if name := slrStr(c.in, "brandProfileName"); name != "" {
		if st.nameTaken(name, b.id) {
			return nil, eumConflict("BrandProfile", name, "a brand profile named %s already exists", name)
		}
		b.name = name
	}
	if v, ok := c.in["deletionProtectionEnabled"].(bool); ok {
		b.protect = v
	}
	b.updated = time.Now().UTC()
	return b.describe(), nil
}

func (s *Server) eumDeleteBrandProfile(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	if b.protect {
		return nil, eumConflict("BrandProfile", b.id, "brand profile %s has deletion protection enabled", b.id)
	}
	for _, a := range b.attrs {
		st.mediaBytes -= int64(len(a.body))
	}
	delete(st.brands, b.id)
	return map[string]any{"brandProfileId": b.id, "brandProfileArn": b.arn}, nil
}

func (s *Server) eumListBrandProfiles(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	list := make([]*eumBrand, 0, len(st.brands))
	for _, b := range st.brands {
		list = append(list, b)
	}
	sort.Slice(list, func(a, b int) bool { return list[a].name < list[b].name })
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, b := range list[start:end] {
		out = append(out, b.describe())
	}
	return map[string]any{"brandProfiles": out, "nextToken": next}, nil
}

// --- attributes ---

// eumAttachment decodes and checks an attachment for attributeType: IMAGE
// takes PNG, JPEG or GIF; DOCUMENT takes PDF.
func eumAttachment(typ, encoded string) ([]byte, string, *slrErr) {
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(body) == 0 || len(body) > eumMaxAttachment {
		return nil, "", eumInvalid("attachmentBody must be base64 of 1 byte to 5 MiB")
	}
	ct := http.DetectContentType(body)
	switch {
	case typ == "IMAGE" && (ct == "image/png" || ct == "image/jpeg" || ct == "image/gif"):
	case typ == "DOCUMENT" && ct == "application/pdf":
	default:
		return nil, "", eumInvalid("a %s attribute can't hold %s content", typ, ct)
	}
	return body, ct, nil
}

func (a *eumAttr) describe(base string, withValue bool) map[string]any {
	out := map[string]any{"attributeName": a.name, "attributeType": a.typ, "createdAt": slrEpoch(a.created), "updatedAt": slrEpoch(a.updated)}
	if a.desc != "" {
		out["description"] = a.desc
	}
	if a.category != "" {
		out["category"] = a.category
	}
	if !withValue {
		return out
	}
	if a.typ == "TEXT" {
		out["attributeValue"] = a.value
	} else {
		out["mediaContentType"] = a.contentType
		out["mediaSizeBytes"] = len(a.body)
		out["mediaDownloadUrl"] = base + "/_stackyard/end-user-messaging/media/" + a.mediaToken
	}
	return out
}

// eumNewAttr builds an attribute from one input entry (no lock needed).
func eumNewAttr(in map[string]any, now time.Time) (*eumAttr, *slrErr) {
	a := &eumAttr{name: slrStr(in, "attributeName"), typ: slrStr(in, "attributeType"), desc: slrStr(in, "description"), category: slrStr(in, "category"), created: now, updated: now}
	body, hasBody := in["attachmentBody"].(string)
	if a.typ == "TEXT" {
		if hasBody {
			return nil, eumInvalid("TEXT attribute %s takes attributeValue, not attachmentBody", a.name)
		}
		value, ok := in["attributeValue"].(string)
		if !ok {
			return nil, eumInvalid("TEXT attribute %s needs an attributeValue", a.name)
		}
		a.value = value
		return a, nil
	}
	if !hasBody {
		return nil, eumInvalid("%s attribute %s needs an attachmentBody", a.typ, a.name)
	}
	raw, ct, err := eumAttachment(a.typ, body)
	if err != nil {
		return nil, err
	}
	a.body, a.contentType, a.mediaToken = raw, ct, slrHex(16)
	return a, nil
}

func (s *Server) eumCreateAttributes(c slrCall) (map[string]any, *slrErr) {
	now := time.Now().UTC()
	var attrs []*eumAttr
	var size int64
	seen := map[string]bool{}
	for _, raw := range slrList(c.in, "attributes") {
		m, _ := raw.(map[string]any)
		a, err := eumNewAttr(m, now)
		if err != nil {
			return nil, err
		}
		if seen[a.name] {
			return nil, eumInvalid("attribute %s is given more than once", a.name)
		}
		seen[a.name] = true
		size += int64(len(a.body))
		attrs = append(attrs, a)
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	token := slrStr(c.in, "clientToken")
	if out := st.remembered(c.op, token); out != nil {
		return out, nil
	}
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	for _, a := range attrs {
		if b.attrs[a.name] != nil {
			return nil, eumConflict("BrandProfileAttribute", a.name, "brand profile %s already has attribute %s", b.id, a.name)
		}
	}
	if len(b.attrs)+len(attrs) > eumMaxAttributes {
		return nil, eumQuota("a brand profile can have at most %d attributes", eumMaxAttributes)
	}
	if st.mediaBytes+size > eumMaxMediaBytes {
		return nil, eumQuota("attachments are limited to %d bytes in all", eumMaxMediaBytes)
	}
	out := make([]any, 0, len(attrs))
	for _, a := range attrs {
		b.attrs[a.name] = a
		item := map[string]any{"attributeName": a.name, "attributeType": a.typ}
		if a.typ != "TEXT" {
			item["mediaDownloadUrl"] = c.base + "/_stackyard/end-user-messaging/media/" + a.mediaToken
		}
		out = append(out, item)
	}
	st.mediaBytes += size
	b.updated = now
	resp := map[string]any{"attributes": out}
	st.remember(c.op, token, resp)
	return resp, nil
}

func (st *eumStore) attr(brandID, name string) (*eumBrand, *eumAttr, *slrErr) {
	b, err := st.brand(brandID)
	if err != nil {
		return nil, nil, err
	}
	a := b.attrs[name]
	if a == nil {
		return nil, nil, eumNotFound("BrandProfileAttribute", name)
	}
	return b, a, nil
}

func (s *Server) eumGetAttribute(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	_, a, err := st.attr(slrStr(c.in, "brandProfileId"), slrStr(c.in, "attributeName"))
	if err != nil {
		return nil, err
	}
	return a.describe(c.base, true), nil
}

func (s *Server) eumUpdateAttribute(c slrCall) (map[string]any, *slrErr) {
	var body []byte
	ct := ""
	encoded, hasBody := c.in["attachmentBody"].(string)
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, a, err := st.attr(slrStr(c.in, "brandProfileId"), slrStr(c.in, "attributeName"))
	if err != nil {
		return nil, err
	}
	value, hasValue := c.in["attributeValue"].(string)
	if a.typ == "TEXT" && hasBody || a.typ != "TEXT" && hasValue {
		return nil, eumInvalid("attribute %s is %s: TEXT attributes take attributeValue, IMAGE and DOCUMENT attributes take attachmentBody", a.name, a.typ)
	}
	if hasBody {
		if body, ct, err = eumAttachment(a.typ, encoded); err != nil {
			return nil, err
		}
		if st.mediaBytes-int64(len(a.body))+int64(len(body)) > eumMaxMediaBytes {
			return nil, eumQuota("attachments are limited to %d bytes in all", eumMaxMediaBytes)
		}
	}
	// Replace the record rather than editing it in place.
	next := *a
	if hasValue {
		next.value = value
	}
	if hasBody {
		st.mediaBytes += int64(len(body)) - int64(len(a.body))
		next.body, next.contentType, next.mediaToken = body, ct, slrHex(16)
	}
	if d, ok := c.in["description"].(string); ok {
		next.desc = d
	}
	if cat, ok := c.in["category"].(string); ok {
		next.category = cat
	}
	next.updated = time.Now().UTC()
	b.attrs[a.name] = &next
	b.updated = next.updated
	out := next.describe(c.base, true)
	delete(out, "mediaDownloadUrl")
	return out, nil
}

func (s *Server) eumDeleteAttribute(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, a, err := st.attr(slrStr(c.in, "brandProfileId"), slrStr(c.in, "attributeName"))
	if err != nil {
		return nil, err
	}
	st.mediaBytes -= int64(len(a.body))
	delete(b.attrs, a.name)
	b.updated = time.Now().UTC()
	return map[string]any{"brandProfileId": b.id, "attributeName": a.name}, nil
}

func (s *Server) eumListAttributes(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	names := slrSortedKeys(b.attrs)
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(names), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, n := range names[start:end] {
		out = append(out, b.attrs[n].describe(c.base, false))
	}
	return map[string]any{"brandProfileAttributes": out, "nextToken": next}, nil
}

// --- registrations (SMS Voice v2) ---

// eumSMSRegistration reads a registration from SMS Voice v2 (by ID or ARN)
// under that store's lock only.
func (s *Server) eumSMSRegistration(idOrArn string) (id, typ, country string, ok bool) {
	st := s.smsvoicev2
	st.mu.Lock()
	defer st.mu.Unlock()
	reg := st.registrations[s3fLastSegment(idOrArn, "registration/")]
	if reg == nil {
		return "", "", "", false
	}
	id, _ = reg["RegistrationId"].(string)
	typ, _ = reg["RegistrationType"].(string)
	country, _ = reg["IsoCountryCode"].(string)
	return id, typ, country, true
}

// eumNewSMSRegistrations creates draft registrations in SMS Voice v2.
func (s *Server) eumNewSMSRegistrations(types []string) []string {
	st := s.smsvoicev2
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := make([]string, 0, len(types))
	for _, typ := range types {
		id := "registration-" + slrHex(16)
		reg := st.ensureRegistrationLocked(id, time.Now().UTC())
		reg["RegistrationType"] = typ
		reg["RegistrationStatus"] = "CREATED"
		ids = append(ids, id)
	}
	return ids
}

// eumAssociate records registration id on b (replacing an older association).
func (b *eumBrand) associate(id, typ string, smart bool, now time.Time) *slrErr {
	regs := make([]eumReg, 0, len(b.regs)+1)
	for _, r := range b.regs {
		if r.id != id {
			regs = append(regs, r)
		}
	}
	if len(regs) >= eumMaxRegsPerBrand {
		return eumQuota("a brand profile can have at most %d registrations", eumMaxRegsPerBrand)
	}
	b.regs = append(regs, eumReg{id: id, typ: typ, created: now, smart: smart})
	return nil
}

func eumJobResults(jobs []*eumJob, ids []string) map[string]any {
	out := make([]any, 0, len(jobs))
	for i, j := range jobs {
		out = append(out, map[string]any{"jobId": j.id, "resourceIdentifier": ids[i]})
	}
	return map[string]any{"results": out}
}

func (s *Server) eumCreateRegistrations(c slrCall) (map[string]any, *slrErr) {
	types := slrStrings(slrList(c.in, "registrationTypes"))
	st := s.endUserMessaging
	st.mu.Lock()
	if out := st.remembered(c.op, slrStr(c.in, "clientToken")); out != nil {
		st.mu.Unlock()
		return out, nil
	}
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err == nil && st.registrations+len(types) > eumMaxRegistrations {
		err = eumQuota("at most %d registrations can be created from brand profiles", eumMaxRegistrations)
	}
	if err == nil && len(b.regs)+len(types) > eumMaxRegsPerBrand {
		err = eumQuota("a brand profile can have at most %d registrations", eumMaxRegsPerBrand)
	}
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	st.registrations += len(types) // reserved before creating them in SMS Voice v2
	brandID := b.id
	st.mu.Unlock()

	ids := s.eumNewSMSRegistrations(types)

	st.mu.Lock()
	defer st.mu.Unlock()
	if b, err = st.brand(brandID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	jobs := make([]*eumJob, 0, len(ids))
	for i, id := range ids {
		if err := b.associate(id, types[i], slrBool(c.in, "smartMatch"), now); err != nil {
			return nil, err
		}
		j, err := st.addJob(c.op, b.id, "REGISTRATION", id, smsVoiceV2RegistrationARN(id))
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	out := eumJobResults(jobs, ids)
	st.remember(c.op, slrStr(c.in, "clientToken"), out)
	return out, nil
}

func (s *Server) eumUpdateRegistrations(c slrCall) (map[string]any, *slrErr) {
	type reg struct{ id, typ string }
	var regs []reg
	for _, raw := range slrStrings(slrList(c.in, "registrationIds")) {
		id, typ, _, ok := s.eumSMSRegistration(raw)
		if !ok {
			return nil, eumNotFound("Registration", raw)
		}
		regs = append(regs, reg{id, typ})
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	if out := st.remembered(c.op, slrStr(c.in, "clientToken")); out != nil {
		return out, nil
	}
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	jobs := make([]*eumJob, 0, len(regs))
	ids := make([]string, 0, len(regs))
	for _, r := range regs {
		if err := b.associate(r.id, r.typ, slrBool(c.in, "smartMatch"), now); err != nil {
			return nil, err
		}
		j, err := st.addJob(c.op, b.id, "REGISTRATION", r.id, smsVoiceV2RegistrationARN(r.id))
		if err != nil {
			return nil, err
		}
		jobs, ids = append(jobs, j), append(ids, r.id)
	}
	out := eumJobResults(jobs, ids)
	st.remember(c.op, slrStr(c.in, "clientToken"), out)
	return out, nil
}

func (s *Server) eumListRegistrations(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(b.regs), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, r := range b.regs[start:end] {
		out = append(out, map[string]any{"registrationId": r.id, "registrationType": r.typ, "createdAt": slrEpoch(r.created), "smartMatchUsed": r.smart})
	}
	return map[string]any{"registrationAssociations": out, "nextToken": next}, nil
}

// eumImported are the TEXT attributes a registration contributes.
func eumImported(typ, country string, now time.Time) []*eumAttr {
	return []*eumAttr{
		{name: "registration-type", typ: "TEXT", value: typ, category: "registration", created: now, updated: now},
		{name: "iso-country-code", typ: "TEXT", value: country, category: "registration", created: now, updated: now},
	}
}

func (s *Server) eumCreateFromRegistration(c slrCall) (map[string]any, *slrErr) {
	tags, err := eumParseTags(slrList(c.in, "tags"))
	if err != nil {
		return nil, err
	}
	regID, typ, country, ok := s.eumSMSRegistration(slrStr(c.in, "registrationId"))
	if !ok {
		return nil, eumNotFound("Registration", slrStr(c.in, "registrationId"))
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	if out := st.remembered(c.op, slrStr(c.in, "clientToken")); out != nil {
		return out, nil
	}
	b, err := st.newBrandLocked(slrStr(c.in, "brandProfileName"), "", false, tags)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	for _, a := range eumImported(typ, country, now) {
		b.attrs[a.name] = a
	}
	_ = b.associate(regID, typ, slrBool(c.in, "smartMatch"), now) // a new profile has room
	j, err := st.addJob(c.op, b.id, "BRAND_PROFILE", b.id, b.arn)
	if err != nil {
		delete(st.brands, b.id)
		return nil, err
	}
	out := eumJobResults([]*eumJob{j}, []string{b.id})
	st.remember(c.op, slrStr(c.in, "clientToken"), out)
	return out, nil
}

func (s *Server) eumUpdateFromRegistration(c slrCall) (map[string]any, *slrErr) {
	regID, typ, country, ok := s.eumSMSRegistration(slrStr(c.in, "registrationId"))
	if !ok {
		return nil, eumNotFound("Registration", slrStr(c.in, "registrationId"))
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	if out := st.remembered(c.op, slrStr(c.in, "clientToken")); out != nil {
		return out, nil
	}
	b, err := st.brand(slrStr(c.in, "brandProfileId"))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	replace := slrStr(c.in, "onAttributeConflict") == "REPLACE"
	imported := eumImported(typ, country, now)
	added := 0
	for _, a := range imported {
		if b.attrs[a.name] == nil {
			added++
		}
	}
	if len(b.attrs)+added > eumMaxAttributes {
		return nil, eumQuota("a brand profile can have at most %d attributes", eumMaxAttributes)
	}
	if err := b.associate(regID, typ, slrBool(c.in, "smartMatch"), now); err != nil {
		return nil, err
	}
	for _, a := range imported {
		if old := b.attrs[a.name]; old == nil || replace {
			if old != nil {
				st.mediaBytes -= int64(len(old.body))
			}
			b.attrs[a.name] = a
		}
	}
	b.updated = now
	j, err := st.addJob(c.op, b.id, "BRAND_PROFILE", b.id, b.arn)
	if err != nil {
		return nil, err
	}
	out := eumJobResults([]*eumJob{j}, []string{b.id})
	st.remember(c.op, slrStr(c.in, "clientToken"), out)
	return out, nil
}
