package server

import (
	"regexp"
	"strconv"
	"time"
)

// Billing credits and preferences. Each credit is drawn down by 5% of its
// initial amount at the close of every billing month it is active (the open
// month shows as an estimate), so remaining amounts, allocation history and
// exhaust dates all follow from the credit's own dates. Split and transfer
// replace a credit with new ones holding its remaining amount. Credit sharing
// preferences decide which accounts a credit is shareable with; changes to
// RI and credit sharing are kept as history.

const billDrawPercent = 5

var billPromoRe = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

type billCredit struct {
	id, account, typ, desc string
	initial                int64 // cents
	start, end             time.Time
	products               []string
}

type billAlloc struct {
	month     time.Time
	cents     int64
	estimated bool
}

type billPrefChange struct {
	feature, key, value string
	period              time.Time
}

// addCredit stores a new credit; callers hold st.mu (or own st).
func (st *billStore) addCredit(account, typ, desc string, cents int64, start, end time.Time, products []string) *billCredit {
	c := &billCredit{
		id: strconv.FormatInt(st.nextCred, 10), account: account, typ: typ, desc: desc,
		initial: cents, start: start, end: end, products: products,
	}
	st.nextCred++
	st.credits[c.id] = c
	return c
}

// allocations lists the monthly draws from the credit's start through the
// open month (estimated); the loop is bounded by the credit's lifetime.
func (c *billCredit) allocations(now time.Time) []billAlloc {
	var out []billAlloc
	left := c.initial
	open := billMonthStart(now)
	for m, i := billMonthStart(c.start), 0; !m.After(open) && m.Before(c.end) && left > 0 && i < 240; m, i = m.AddDate(0, 1, 0), i+1 {
		draw := min(c.initial*billDrawPercent/100, left)
		estimated := m.Equal(open)
		out = append(out, billAlloc{month: m, cents: draw, estimated: estimated})
		if !estimated {
			left -= draw
		}
	}
	return out
}

func (c *billCredit) remaining(now time.Time) (left, estimated int64, exhausted time.Time) {
	left = c.initial
	estimated = c.initial
	for _, a := range c.allocations(now) {
		estimated -= a.cents
		if !a.estimated {
			left -= a.cents
			if left == 0 {
				exhausted = a.month.AddDate(0, 1, 0)
			}
		}
	}
	return left, estimated, exhausted
}

func (c *billCredit) service() string {
	if len(c.products) > 0 {
		return c.products[0]
	}
	return "Amazon Elastic Compute Cloud"
}

// sharedWith lists accounts a credit can be shared with under the
// CREDIT_SHARING preference; callers hold st.mu.
func (st *billStore) sharedWith() []string {
	out := []string{}
	for _, a := range organizationsAccounts {
		if st.prefValue("CREDIT_SHARING", a.ID) == "ENABLED" {
			out = append(out, a.ID)
		}
	}
	return out
}

func (st *billStore) creditView(c *billCredit, now time.Time) map[string]any {
	left, estimated, exhausted := c.remaining(now)
	status := "ENABLED"
	if left == 0 || !now.Before(c.end) {
		status = "DISABLED"
	}
	sharing := st.prefValue("CREDIT_SHARING", c.account) == "ENABLED"
	out := map[string]any{
		"creditId": c.id, "accountId": c.account, "creditType": c.typ, "description": c.desc,
		"initialAmount": billAmount(c.initial), "remainingAmount": billAmount(left), "estimatedAmount": billAmount(max(estimated, 0)),
		"applicableProductNames": c9AnyStrings(c.products), "startDate": c9Epoch(c.start), "endDate": c9Epoch(c.end),
		"applicationType": "BEFORE_CROSS_SERVICE_DISCOUNTS", "accountHasCreditSharingEnabled": sharing,
		"creditConsoleVisibility": "VISIBLE", "creditSharingType": "DEFAULT", "creditStatus": status,
		"purchaseTypeApplications": []any{"OnDemand", "SavingsPlans"},
	}
	if sharing {
		out["shareableAccounts"] = c9AnyStrings(st.sharedWith())
	} else {
		out["creditSharingType"] = "DISABLED"
	}
	if !exhausted.IsZero() {
		out["exhaustDate"] = c9Epoch(exhausted)
	}
	return out
}

func (s *Server) billGetCredits(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	account := c9Str(in, "accountId")
	if !billAccountRe.MatchString(account) {
		return nil, billInvalid("accountId must be a 12-digit account ID.")
	}
	from, _, err := c9Time(in, "startDate")
	if err != nil {
		return nil, err
	}
	to, hasTo, err := c9Time(in, "endDate")
	if err != nil {
		return nil, err
	}
	if hasTo && to.Before(from) {
		return nil, billInvalid("endDate must not be before startDate.")
	}
	payer, _ := c9Bool(in, "payerAccountFlag")
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	items := []any{}
	for _, id := range billSortedKeys(st.credits) {
		c := st.credits[id]
		switch {
		case c.account != account && !(payer && account == billAccount),
			c.end.Before(from),
			hasTo && c.start.After(to):
			continue
		}
		items = append(items, st.creditView(c, now))
	}
	return map[string]any{"credits": items}, nil
}

func (s *Server) billCreditAllocationHistory(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	from, _, err := c9Time(in, "startDate")
	if err != nil {
		return nil, err
	}
	to, _, err := c9Time(in, "endDate")
	if err != nil {
		return nil, err
	}
	if to.Before(from) {
		return nil, billInvalid("endDate must not be before startDate.")
	}
	account := c9Str(in, "accountId")
	want := ""
	if v, ok := in["creditId"].(float64); ok {
		want = strconv.FormatInt(int64(v), 10)
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC()
	items := []any{}
	for _, id := range billSortedKeys(st.credits) {
		c := st.credits[id]
		if c.account != account || (want != "" && want != id) {
			continue
		}
		for _, a := range c.allocations(now) {
			if a.month.AddDate(0, 1, 0).Before(from) || a.month.After(to) {
				continue
			}
			items = append(items, map[string]any{
				"creditId": c.id, "creditAmount": billAmount(a.cents), "description": c.desc, "accountId": c.account,
				"appliedServiceName": c.service(), "billingMonth": a.month.Format("2006-01"), "isEstimatedBill": a.estimated,
			})
		}
	}
	start, end, next, perr := billPage(in, len(items), 1000)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"creditAllocationHistoryList": items[start:end], "partialResults": false, "nextToken": next}, nil
}

func (s *Server) billRedeemCredits(req c9Request) (map[string]any, *c9Err) {
	code := c9Str(req.in, "promoCode")
	if !billPromoRe.MatchString(code) {
		return nil, billInvalid("The promo code isn't valid.")
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.redeemed[code] {
		return nil, billInvalid("The promo code has already been redeemed.")
	}
	if len(st.redeemed) >= billMaxRedeemed || len(st.credits) >= billMaxCredits {
		return nil, billQuota("No more credits can be redeemed.")
	}
	st.redeemed[code] = true
	now := time.Now().UTC()
	dollars := 50 + int64(billHash("promo", code)%20)*25
	st.addCredit(billAccount, "Promotional", "Promo code "+code, dollars*100, now, now.AddDate(1, 0, 0), nil)
	return map[string]any{}, nil
}

// credit returns a credit with something left to split or transfer; callers hold st.mu.
func (st *billStore) credit(id string, now time.Time) (*billCredit, int64, *c9Err) {
	c := st.credits[id]
	if c == nil {
		return nil, 0, billNotFound("Credit %s doesn't exist.", id)
	}
	left, _, _ := c.remaining(now)
	if left == 0 || !now.Before(c.end) {
		return nil, 0, billConflict("Credit %s has nothing left to use.", id)
	}
	return c, left, nil
}

func (s *Server) billSplitCredit(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	id, token := c9Str(in, "creditId"), c9Str(in, "clientToken")
	dry, _ := c9Bool(in, "dryRun")
	type portion struct {
		cents int64
		desc  string
	}
	var portions []portion
	var total int64
	for _, p := range c9List(in, "portions") {
		pm, _ := p.(map[string]any)
		cents, ok := billParseMoney(c9Str(pm, "amount"))
		if !ok || cents == 0 {
			return nil, billInvalid("Each portion needs a positive amount in whole cents.")
		}
		total += cents
		portions = append(portions, portion{cents, c9Str(pm, "description")})
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if prev, ok := st.tokens["SplitCredit#"+token]; ok && token != "" && !dry {
		return prev, nil
	}
	now := time.Now().UTC()
	c, left, err := st.credit(id, now)
	if err != nil {
		return nil, err
	}
	if total != left {
		return nil, billInvalid("Portions add up to %s but credit %s has %s remaining.", billMoney(total), id, billMoney(left))
	}
	if !dry && len(st.credits)-1+len(portions) > billMaxCredits {
		return nil, billQuota("No more credits can be created.")
	}
	children := make([]any, 0, len(portions))
	for _, p := range portions {
		child := map[string]any{"amount": billMoney(p.cents)}
		if !dry {
			desc := p.desc
			if desc == "" {
				desc = c.desc
			}
			child["creditId"] = st.addCredit(c.account, c.typ, desc, p.cents, now, c.end, c.products).id
		}
		children = append(children, child)
	}
	out := map[string]any{"parentCreditId": id, "childCredits": children, "dryRun": dry}
	if !dry {
		delete(st.credits, id)
		if token != "" {
			st.remember("SplitCredit#"+token, out)
		}
	}
	return out, nil
}

func (s *Server) billTransferCredit(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	id, dest, token := c9Str(in, "creditId"), c9Str(in, "destinationAccountId"), c9Str(in, "clientToken")
	dry, _ := c9Bool(in, "dryRun")
	if _, ok := s.organizations.account(dest); !ok {
		return nil, billInvalid("Account %s isn't in the organization.", dest)
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	if prev, ok := st.tokens["TransferCredit#"+token]; ok && token != "" && !dry {
		return prev, nil
	}
	now := time.Now().UTC()
	c, left, err := st.credit(id, now)
	if err != nil {
		return nil, err
	}
	if c.account == dest {
		return nil, billInvalid("Credit %s already belongs to account %s.", id, dest)
	}
	out := map[string]any{"sourceCreditId": id, "destinationAccountId": dest, "amount": billMoney(left), "dryRun": dry}
	if !dry {
		out["newCreditId"] = st.addCredit(dest, c.typ, c.desc, left, now, c.end, c.products).id
		delete(st.credits, id)
		if token != "" {
			st.remember("TransferCredit#"+token, out)
		}
	}
	return out, nil
}

// ---- billing preferences ----

var billHistoryOf = map[string]string{"RI_SHARING_HISTORY": "RI_SHARING", "CREDIT_SHARING_HISTORY": "CREDIT_SHARING"}

func billPrefDefault(feature string) string {
	switch feature {
	case "RI_SHARING", "CREDIT_SHARING", "CREDIT_LEVEL_SHARING", "BENEFIT_LEVEL_SHARING":
		return "ENABLED"
	}
	return "DISABLED"
}

// prefValue is key's setting for feature; callers hold st.mu.
func (st *billStore) prefValue(feature, key string) string {
	if v, ok := st.prefs[feature][key]; ok {
		return v
	}
	return billPrefDefault(feature)
}

func billPrefSummary(feature, key, value string) map[string]any {
	out := map[string]any{"feature": feature, "key": key, "value": value}
	for _, a := range organizationsAccounts {
		if a.ID == key {
			out["accountId"], out["accountName"] = a.ID, a.Name
		}
	}
	return out
}

func (s *Server) billGetPreferences(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	features := c9Strings(in, "features")
	if len(features) != 1 {
		return nil, billInvalid("Name exactly one feature.")
	}
	feature := features[0]
	var keys map[string]bool
	for _, f := range c9List(in, "filters") {
		fm, _ := f.(map[string]any)
		keys = invcSet(c9Strings(fm, "value"))
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	items := []any{}
	if base, ok := billHistoryOf[feature]; ok {
		for i := len(st.history) - 1; i >= 0; i-- {
			h := st.history[i]
			if h.feature != base || (keys != nil && !keys[h.key]) {
				continue
			}
			sum := billPrefSummary(feature, h.key, h.value)
			sum["billingPeriod"] = map[string]any{"year": h.period.Year(), "month": int(h.period.Month())}
			items = append(items, sum)
		}
	} else {
		set := map[string]string{}
		for _, a := range organizationsAccounts {
			set[a.ID] = billPrefDefault(feature)
		}
		for k, v := range st.prefs[feature] {
			set[k] = v
		}
		for _, k := range billSortedKeys(set) {
			if keys == nil || keys[k] {
				items = append(items, billPrefSummary(feature, k, set[k]))
			}
		}
	}
	start, end, next, err := billPage(in, len(items), 50)
	if err != nil {
		return nil, err
	}
	return map[string]any{"billingPreferences": items[start:end], "nextToken": next}, nil
}

func (s *Server) billUpdatePreferences(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	feature := c9Str(in, "feature")
	if _, ok := billHistoryOf[feature]; ok {
		return nil, billInvalid("%s is read-only; update %s instead.", feature, billHistoryOf[feature])
	}
	entries := c9List(in, "billingPreferencesPerKey")
	if len(entries) > 100 {
		return nil, billInvalid("At most 100 keys can be updated at once.")
	}
	st := s.billing
	st.mu.Lock()
	defer st.mu.Unlock()
	next := make(map[string]string, len(st.prefs[feature])+len(entries))
	for k, v := range st.prefs[feature] {
		next[k] = v
	}
	period := billMonthStart(time.Now().UTC())
	var changes []billPrefChange
	for _, e := range entries {
		em, _ := e.(map[string]any)
		k, v := c9Str(em, "key"), c9Str(em, "value")
		next[k] = v
		changes = append(changes, billPrefChange{feature: feature, key: k, value: v, period: period})
	}
	if len(next) > billMaxPrefKeys {
		return nil, billQuota("A feature can hold at most %d keys.", billMaxPrefKeys)
	}
	st.prefs[feature] = next
	if feature == "RI_SHARING" || feature == "CREDIT_SHARING" {
		hist := append(append([]billPrefChange(nil), st.history...), changes...)
		if over := len(hist) - billMaxHistory; over > 0 {
			hist = hist[over:]
		}
		st.history = hist
	}
	return map[string]any{}, nil
}
