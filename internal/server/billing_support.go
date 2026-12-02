package server

import (
	"fmt"
	"time"
)

// Support charges, derived from the organization's accounts: each account
// has a deterministic support-eligible spend per month (prorated from the
// day it joined), and Enterprise and Business support charges follow the
// published tiered percentages over that spend, with plan minimums. These
// calls read no billing state, so they take no lock.

type billTier struct {
	min, max int64 // cents; max 0 = unbounded
	pct      int64 // percent of the spend in the tier
}

var (
	billEnterpriseTiers = []billTier{{0, 150_000_00, 10}, {150_000_00, 500_000_00, 7}, {500_000_00, 1_000_000_00, 5}, {1_000_000_00, 0, 3}}
	billBusinessTiers   = []billTier{{0, 10_000_00, 10}, {10_000_00, 80_000_00, 7}, {80_000_00, 250_000_00, 5}, {250_000_00, 0, 3}}
	billServiceSplit    = []struct {
		code string
		pct  int64
	}{{"AmazonEC2", 60}, {"AmazonRDS", 30}, {"AmazonS3", 10}}
)

const (
	billEnterpriseMinimum = 15_000_00
	billBusinessMinimum   = 100_00
)

// billCharge applies tiers to spend, returning the total and each tier's share.
func billCharge(spend int64, tiers []billTier) (int64, []int64) {
	var total int64
	parts := make([]int64, len(tiers))
	for i, t := range tiers {
		hi := spend
		if t.max > 0 {
			hi = min(spend, t.max)
		}
		if hi > t.min {
			parts[i] = (hi - t.min) * t.pct / 100
			total += parts[i]
		}
	}
	return total, parts
}

func billTierLabel(t billTier) string {
	if t.max == 0 {
		return fmt.Sprintf("%d%% of monthly spend over $%s", t.pct, billMoney(t.min))
	}
	return fmt.Sprintf("%d%% of monthly spend from $%s to $%s", t.pct, billMoney(t.min), billMoney(t.max))
}

// billAccountMonth is one account's share of a billing month.
type billAccountMonth struct {
	account          organizationsAccount
	from, start, end time.Time // from: when the account's billable time begins
	spend, prorated  int64
}

// billMonthAccounts lists accounts billed in month; month must have started.
func billMonthAccounts(month time.Time, only string) ([]billAccountMonth, *c9Err) {
	now := time.Now().UTC()
	end := month.AddDate(0, 1, 0)
	if month.After(now) {
		return nil, billNotFound("No charges exist yet for %s.", month.Format("2006-01"))
	}
	var out []billAccountMonth
	for _, a := range organizationsAccounts {
		if (only != "" && a.ID != only) || !a.Joined.Before(end) {
			continue
		}
		from := month
		if a.Joined.After(from) {
			from = a.Joined
		}
		spend := 20_000_00 + int64(billHash("spend", a.ID, month.Format("2006-01"))%180_000_00)
		prorated := spend * int64(end.Sub(from)/time.Second) / int64(end.Sub(month)/time.Second)
		out = append(out, billAccountMonth{account: a, from: from, start: month, end: end, spend: spend, prorated: prorated})
	}
	if len(out) == 0 {
		return nil, billNotFound("No support charges exist for %s.", month.Format("2006-01"))
	}
	return out, nil
}

func billPlan(name string, tiers []billTier, minimum int64, start time.Time) map[string]any {
	list := make([]any, 0, len(tiers))
	for _, t := range tiers {
		tier := map[string]any{
			"tierMinimum": billMoney(t.min), "baseCharge": "0.00", "additionalPercentageOfAggregateCharges": fmt.Sprintf("%d", t.pct),
			"aggregateChargesAdjustment": "0.00", "incremental": true,
		}
		if t.max > 0 {
			tier["tierMaximum"] = billMoney(t.max)
		}
		list = append(list, tier)
	}
	return map[string]any{
		"pricingPlanId": "plan-" + name, "name": name + " Support", "description": "Tiered percentage of monthly AWS usage",
		"startDate": c9Epoch(start), "planDiscountPercent": "0", "discountAppliesToMinimumCharge": false,
		"minimumCharge": billMoney(minimum), "tiered": "true", "tiers": list,
	}
}

func billPercent(part, whole int64) string {
	if whole == 0 {
		return "0.00"
	}
	bp := part * 10000 / whole
	return fmt.Sprintf("%d.%02d", bp/100, bp%100)
}

func (s *Server) billEnterpriseSummary(req c9Request) (map[string]any, *c9Err) {
	month, err := billParseMonth(c9Str(req.in, "billingMonth"))
	if err != nil {
		return nil, err
	}
	accts, err := billMonthAccounts(month, "")
	if err != nil {
		return nil, err
	}
	var spend int64
	for _, a := range accts {
		spend += a.prorated
	}
	charge, _ := billCharge(spend, billEnterpriseTiers)
	charge = max(charge, billEnterpriseMinimum)
	end := month.AddDate(0, 1, 0)
	return map[string]any{
		"payerAccountId": billAccount, "billingMonth": month.Format("2006-01"),
		"billingPeriodStartDate": c9Epoch(month), "billingPeriodEndDate": c9Epoch(end),
		"isEstimated": time.Now().UTC().Before(end), "billDate": c9Epoch(end),
		"supportCharge": billMoney(charge), "totalSupportCharge": billMoney(charge), "supportDiscount": "0.00",
		"totalSupportEligibleSpend": billMoney(spend), "totalSupportEligibleUsageSpend": billMoney(spend * 80 / 100),
		"totalSupportEligibleReservedInstanceSpend": billMoney(spend * 12 / 100),
		"totalSupportEligibleSavingsPlanSpend":      billMoney(spend - spend*80/100 - spend*12/100),
		"supportChargePercentage":                   billPercent(charge, spend),
		"supportEffectivePricingPlan":               billPlan("Enterprise", billEnterpriseTiers, billEnterpriseMinimum, billPrimaryCreated),
	}, nil
}

func (s *Server) billEnterpriseContract(req c9Request) (map[string]any, *c9Err) {
	month, err := billParseMonth(c9Str(req.in, "billingMonth"))
	if err != nil {
		return nil, err
	}
	accts, err := billMonthAccounts(month, "")
	if err != nil {
		return nil, err
	}
	payers := make([]any, 0, len(accts))
	for _, a := range accts {
		payers = append(payers, map[string]any{"accountId": a.account.ID, "isGdn": false})
	}
	return map[string]any{
		"isContractActive": true, "supportAllocationMethod": "PAYER_ACCOUNT",
		"supportReservedInstanceTreatmentMethod": "AMORTIZED", "supportSavingsPlansTreatmentMethod": "AMORTIZED",
		"supportReservedInstanceAmortizationStartDate": c9Epoch(billPrimaryCreated),
		"supportSavingsPlansAmortizationStartDate":     c9Epoch(billPrimaryCreated),
		"supportProrateStartDate":                      c9Epoch(billPrimaryCreated),
		"contractPayerAccountIds":                      payers,
		"chargedPayerAccountIds":                       []any{map[string]any{"accountId": billAccount, "chargePercentage": "100"}},
		"additionalSupportCharge":                      []any{}, "additionalSupportEligibleUsageSpend": []any{},
		"pricingPlans": []any{billPlan("Enterprise", billEnterpriseTiers, billEnterpriseMinimum, billPrimaryCreated)},
	}, nil
}

func (s *Server) billEnterpriseLinkedCharges(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	month, err := billParseMonth(c9Str(in, "billingMonth"))
	if err != nil {
		return nil, err
	}
	accts, err := billMonthAccounts(month, c9Str(in, "accountId"))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(accts))
	for _, a := range accts {
		byService := make([]any, 0, len(billServiceSplit))
		for _, sp := range billServiceSplit {
			byService = append(byService, map[string]any{"serviceCode": sp.code, "totalSupportEligibleSpend": billMoney(a.prorated * sp.pct / 100)})
		}
		period := []any{map[string]any{"beginDate": c9Epoch(a.from), "endDate": c9Epoch(a.end)}}
		items = append(items, map[string]any{
			"accountId": a.account.ID, "payerAccountId": billAccount, "accountType": "LINKED",
			"billableSeconds": int64(a.end.Sub(a.from) / time.Second), "totalSeconds": int64(a.end.Sub(a.start) / time.Second),
			"totalSupportEligibleSpend": billMoney(a.spend), "proratedTotalSupportEligibleSpend": billMoney(a.prorated),
			"linkedTimePeriods": period, "subscriptionTimePeriods": deepCopyAny(period),
			"totalSupportEligibleReservedInstanceSpend": billMoney(a.prorated * 12 / 100),
			"totalSupportEligibleSavingsPlanSpend":      billMoney(a.prorated * 8 / 100),
			"supportEligibleSpendByService":             byService,
		})
	}
	start, end, next, perr := billPage(in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"linkedAccount": items[start:end], "nextToken": next}, nil
}

func (s *Server) billBusinessCharges(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	month, err := billParseMonth(c9Str(in, "billingMonth"))
	if err != nil {
		return nil, err
	}
	accts, err := billMonthAccounts(month, c9Str(in, "accountId"))
	if err != nil {
		return nil, err
	}
	var totalCharge, totalSpend int64
	items := make([]any, 0, len(accts))
	for _, a := range accts {
		charge, parts := billCharge(a.prorated, billBusinessTiers)
		charge = max(charge, billBusinessMinimum)
		tiers := make([]any, 0, len(parts))
		for i, t := range billBusinessTiers {
			hi := a.prorated
			if t.max > 0 {
				hi = min(hi, t.max)
			}
			tiers = append(tiers, map[string]any{
				"tierDescription": billTierLabel(t), "tierRate": fmt.Sprintf("%d", t.pct), "usageSlice": billMoney(max(hi-t.min, 0)),
				"tierCharge": billMoney(parts[i]), "chargePeriodStartDate": c9Epoch(a.from), "chargePeriodEndDate": c9Epoch(a.end),
			})
		}
		byService := make([]any, 0, len(billServiceSplit))
		for _, sp := range billServiceSplit {
			byService = append(byService, map[string]any{
				"contributingService": sp.code, "itemType": "Usage", "chargeAmount": billMoney(a.prorated * sp.pct / 100), "currency": "USD",
			})
		}
		totalCharge += charge
		totalSpend += a.prorated
		items = append(items, map[string]any{
			"accountId": a.account.ID, "supportPlanName": "Business", "totalCharge": billMoney(charge),
			"totalUsageBasis": billMoney(a.prorated), "tierCharges": tiers, "supportEligibleSpendByService": byService,
		})
	}
	start, end, next, perr := billPage(in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{
		"billingMonth": month.Format("2006-01"), "isEstimated": time.Now().UTC().Before(month.AddDate(0, 1, 0)),
		"totalSupportCharge": billMoney(totalCharge), "totalSupportEligibleSpend": billMoney(totalSpend),
		"accountCount": len(items), "accountCharges": items[start:end], "nextToken": next,
	}, nil
}

// billBusinessHistory lists each account's yearly Business support terms,
// renewed every year from the day it joined.
func (s *Server) billBusinessHistory(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	from, hasFrom, err := c9Time(in, "startDate")
	if err != nil {
		return nil, err
	}
	to, hasTo, err := c9Time(in, "endDate")
	if err != nil {
		return nil, err
	}
	if v := c9Str(in, "billingMonth"); v != "" {
		month, merr := billParseMonth(v)
		if merr != nil {
			return nil, merr
		}
		from, to, hasFrom, hasTo = month, month.AddDate(0, 1, 0), true, true
	}
	only := c9Str(in, "accountId")
	now := time.Now().UTC()
	items := []any{}
	for _, a := range organizationsAccounts {
		if only != "" && a.ID != only {
			continue
		}
		for start, i := a.Joined, 0; !start.After(now) && i < 100; start, i = start.AddDate(1, 0, 0), i+1 {
			end := start.AddDate(1, 0, 0)
			if (hasFrom && !end.After(from)) || (hasTo && !start.Before(to)) {
				continue
			}
			items = append(items, map[string]any{
				"accountId": a.ID, "planName": "Business", "contractStartDate": c9Epoch(start), "contractEndDate": c9Epoch(end),
			})
		}
	}
	start, end, next, perr := billPage(in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"subscriptionContracts": items[start:end], "nextToken": next}, nil
}
