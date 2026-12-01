package server

import (
	"crypto/sha256"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Notify code configurations and one-time-code verifications. A code is
// derived from its verification ID (SHA-256 of "eum-code:"+verificationId,
// one byte per character, mapped into the code type's alphabet), so tests and
// examples can compute the code that the SMS, voice call or WhatsApp message
// would have carried.

type eumConfig struct {
	id, arn, name, token string
	params, channels     map[string]any
	protect              bool
	created, updated     time.Time
	tags                 []eumTag
}

type eumVerification struct {
	id, dest, ref, code string
	expires             time.Time
	attemptsLeft        int
	done                bool
}

var eumDefaultCode = map[string]any{"codeType": "NUMERIC", "codeLength": float64(6), "validityPeriodMinutes": float64(10), "maxAttempts": float64(3)}

func (c *eumConfig) describe() map[string]any {
	return map[string]any{"notifyCodeConfiguration": map[string]any{
		"notifyCodeConfigurationId": c.id, "notifyCodeConfigurationArn": c.arn, "notifyCodeConfigurationName": c.name,
		"codeConfigurationParameters": slrClone(c.params), "channelParameters": slrClone(c.channels),
		"deletionProtectionEnabled": c.protect, "createdAt": slrEpoch(c.created), "updatedAt": slrEpoch(c.updated),
	}}
}

// eumMerge returns base with the members of over set (a new map).
func eumMerge(base, over map[string]any) map[string]any {
	out := slrCloneMap(base)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range over {
		out[k] = slrClone(v)
	}
	return out
}

// eumChannels merges channel parameters per channel; an update may clear a
// string member by sending "".
func eumChannels(base, over map[string]any) map[string]any {
	out := slrCloneMap(base)
	if out == nil {
		out = map[string]any{}
	}
	for ch, raw := range over {
		params, _ := raw.(map[string]any)
		merged := eumMerge(slrMap(out, ch), params)
		for k, v := range merged {
			if s, ok := v.(string); ok && s == "" {
				delete(merged, k)
			}
		}
		out[ch] = merged
	}
	return out
}

func (st *eumStore) config(idOrArn string) (*eumConfig, *slrErr) {
	c := st.configs[s3fLastSegment(idOrArn, "notify-code-configuration/")]
	if c == nil {
		return nil, eumNotFound("NotifyCodeConfiguration", idOrArn)
	}
	return c, nil
}

func (s *Server) eumCreateConfig(c slrCall) (map[string]any, *slrErr) {
	tags, err := eumParseTags(slrList(c.in, "tags"))
	if err != nil {
		return nil, err
	}
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	token, name := slrStr(c.in, "clientToken"), slrStr(c.in, "notifyCodeConfigurationName")
	for _, cfg := range st.configs {
		if token != "" && cfg.token == token {
			return cfg.describe(), nil
		}
		if cfg.name == name {
			return nil, eumConflict("NotifyCodeConfiguration", cfg.id, "a notify code configuration named %s already exists", name)
		}
	}
	if len(st.configs) >= eumMaxConfigs {
		return nil, eumQuota("at most %d notify code configurations can exist", eumMaxConfigs)
	}
	id := "ncc-" + slrHex(16)
	now := time.Now().UTC()
	cfg := &eumConfig{id: id, arn: "arn:aws:end-user-messaging:" + eumRegion + ":" + eumAccount + ":notify-code-configuration/" + id, name: name, token: token,
		params: eumMerge(eumDefaultCode, slrMap(c.in, "codeConfigurationParameters")), channels: eumChannels(nil, slrMap(c.in, "channelParameters")),
		protect: slrBool(c.in, "deletionProtectionEnabled"), created: now, updated: now, tags: tags}
	st.configs[id] = cfg
	return cfg.describe(), nil
}

func (s *Server) eumGetConfig(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.config(slrStr(c.in, "notifyCodeConfigurationId"))
	if err != nil {
		return nil, err
	}
	return cfg.describe(), nil
}

func (s *Server) eumUpdateConfig(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.config(slrStr(c.in, "notifyCodeConfigurationId"))
	if err != nil {
		return nil, err
	}
	if name := slrStr(c.in, "notifyCodeConfigurationName"); name != "" && name != cfg.name {
		for _, other := range st.configs {
			if other.name == name {
				return nil, eumConflict("NotifyCodeConfiguration", other.id, "a notify code configuration named %s already exists", name)
			}
		}
		cfg.name = name
	}
	cfg.params = eumMerge(cfg.params, slrMap(c.in, "codeConfigurationParameters"))
	cfg.channels = eumChannels(cfg.channels, slrMap(c.in, "channelParameters"))
	if v, ok := c.in["deletionProtectionEnabled"].(bool); ok {
		cfg.protect = v
	}
	cfg.updated = time.Now().UTC()
	return cfg.describe(), nil
}

func (s *Server) eumDeleteConfig(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := st.config(slrStr(c.in, "notifyCodeConfigurationId"))
	if err != nil {
		return nil, err
	}
	if cfg.protect {
		return nil, eumConflict("NotifyCodeConfiguration", cfg.id, "notify code configuration %s has deletion protection enabled", cfg.id)
	}
	delete(st.configs, cfg.id)
	return map[string]any{}, nil
}

func (s *Server) eumListConfigs(c slrCall) (map[string]any, *slrErr) {
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	list := make([]*eumConfig, 0, len(st.configs))
	for _, cfg := range st.configs {
		list = append(list, cfg)
	}
	sort.Slice(list, func(a, b int) bool { return list[a].name < list[b].name })
	limit, _ := slrInt(c.in, "maxResults")
	start, end, next, err := slrPage(len(list), slrStr(c.in, "nextToken"), int(limit), 100)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, end-start)
	for _, cfg := range list[start:end] {
		out = append(out, cfg.describe()["notifyCodeConfiguration"])
	}
	return map[string]any{"notifyCodeConfigurations": out, "nextToken": next}, nil
}

// --- verifications ---

// eumOrigination checks an origination identity for channel: an SMS Voice
// v2 phone number (ID, ARN or number), pool or, for TEXT, sender ID; a Social
// Messaging phone number for WHATSAPP. The configuration set, when named,
// must exist in SMS Voice v2. Each store is read under its own lock only.
func (s *Server) eumOrigination(channel, identity, configSet string) *slrErr {
	if channel == "WHATSAPP" {
		sm := s.socialmessaging
		sm.mu.Lock()
		defer sm.mu.Unlock()
		for id, p := range sm.phoneNumbers {
			if id == s3fLastSegment(identity, "/") || p["phoneNumber"] == identity {
				return nil
			}
		}
		return eumNotFound("OriginationIdentity", identity)
	}
	st := s.smsvoicev2
	st.mu.Lock()
	defer st.mu.Unlock()
	if configSet != "" && st.configurationSets[configSet] == nil {
		return eumNotFound("ConfigurationSet", configSet)
	}
	for _, p := range st.phoneNumbers {
		if p["PhoneNumberId"] == identity || p["PhoneNumberArn"] == identity || p["PhoneNumber"] == identity {
			if caps, _ := p["NumberCapabilities"].([]any); channel == "VOICE" && !eumContains(caps, "VOICE") {
				return eumInvalid("phone number %s can't place voice calls", identity)
			}
			return nil
		}
	}
	for _, p := range st.pools {
		if p["PoolId"] == identity || p["PoolArn"] == identity {
			return nil
		}
	}
	for _, sid := range st.senderIDs {
		if sid["SenderId"] == identity || sid["SenderIdArn"] == identity {
			if channel != "TEXT" {
				return eumInvalid("sender ID %s can only send text messages", identity)
			}
			return nil
		}
	}
	return eumNotFound("OriginationIdentity", identity)
}

func eumContains(items []any, want string) bool {
	for _, v := range items {
		if v == want {
			return true
		}
	}
	return false
}

// eumWhatsAppTemplate checks that a template name exists in Social Messaging.
func (s *Server) eumWhatsAppTemplate(name string) bool {
	sm := s.socialmessaging
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, t := range sm.templates {
		if t["name"] == name {
			return true
		}
	}
	return false
}

// eumCode derives the code a verification sends.
func eumCode(verificationID, codeType string, length int) string {
	alphabet := "0123456789"
	switch codeType {
	case "ALPHA":
		alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	case "ALPHANUMERIC":
		alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	}
	sum := sha256.Sum256([]byte("eum-code:" + verificationID))
	length = min(max(length, 4), 8)
	out := make([]byte, length)
	for i := range out {
		out[i] = alphabet[int(sum[i])%len(alphabet)]
	}
	return string(out)
}

func (s *Server) eumSendVerification(c slrCall) (map[string]any, *slrErr) {
	in := c.in
	channel, dest := slrStr(in, "channel"), slrStr(in, "destinationIdentity")
	if !strings.HasPrefix(dest, "+") || len(dest) < 8 || strings.Trim(dest[1:], "0123456789") != "" {
		return nil, eumInvalid("destinationIdentity must be an E.164 phone number")
	}
	st := s.endUserMessaging
	params, channels := eumMerge(eumDefaultCode, nil), map[string]any{}
	if ref := slrStr(in, "notifyCodeConfiguration"); ref != "" {
		st.mu.Lock()
		cfg, err := st.config(ref)
		if err == nil {
			params, channels = eumMerge(cfg.params, nil), eumChannels(cfg.channels, nil)
		}
		st.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	params = eumMerge(params, slrMap(in, "overrideCodeConfigurationParameters"))
	channels = eumChannels(channels, slrMap(in, "overrideChannelParameters"))
	if err := s.eumOrigination(channel, slrStr(in, "originationIdentity"), slrStr(in, "configurationSetName")); err != nil {
		return nil, err
	}
	if channel == "WHATSAPP" {
		name := slrStr(slrMap(channels, "whatsApp"), "whatsAppTemplateName")
		if name == "" {
			return nil, eumInvalid("WHATSAPP verifications need channelParameters.whatsApp.whatsAppTemplateName")
		}
		if !s.eumWhatsAppTemplate(name) {
			return nil, eumNotFound("WhatsAppTemplate", name)
		}
	}
	length, _ := slrInt(params, "codeLength")
	validity, _ := slrInt(params, "validityPeriodMinutes")
	attempts, _ := slrInt(params, "maxAttempts")
	id := "verification-" + slrHex(16)
	v := &eumVerification{id: id, dest: dest, ref: slrStr(in, "referenceId"), code: eumCode(id, slrStr(params, "codeType"), int(length)),
		expires: time.Now().Add(time.Duration(min(max(validity, 1), 60)) * time.Minute), attemptsLeft: int(min(max(attempts, 1), 5))}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	live := st.verifications[:0:0]
	for _, old := range st.verifications {
		if !old.done && now.Before(old.expires) {
			live = append(live, old)
		}
	}
	if len(live) >= eumMaxVerifications {
		st.verifications = live
		return nil, eumQuota("at most %d verifications can be pending", eumMaxVerifications)
	}
	st.verifications = append(live, v)
	return map[string]any{"verificationId": id, "messageId": uuid.NewString()}, nil
}

// eumValidateVerification checks a code against the newest pending
// verification for the destination (and reference ID, when given). A wrong
// code uses up an attempt; a right one completes the verification.
func (s *Server) eumValidateVerification(c slrCall) (map[string]any, *slrErr) {
	dest, ref, code := slrStr(c.in, "destinationIdentity"), slrStr(c.in, "referenceId"), slrStr(c.in, "code")
	st := s.endUserMessaging
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	for i := len(st.verifications) - 1; i >= 0; i-- {
		v := st.verifications[i]
		if v.done || v.dest != dest || (ref != "" && v.ref != ref) {
			continue
		}
		if now.After(v.expires) || v.attemptsLeft <= 0 {
			break
		}
		next := *v
		if strings.EqualFold(code, v.code) {
			next.done = true
			st.verifications[i] = &next
			return map[string]any{"status": "VALID"}, nil
		}
		next.attemptsLeft--
		st.verifications[i] = &next
		break
	}
	return map[string]any{"status": "INVALID"}, nil
}
