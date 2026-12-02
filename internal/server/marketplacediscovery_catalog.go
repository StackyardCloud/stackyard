package server

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// The Marketplace Discovery catalog: a fixed set of public listings, each one
// product with offers (and an offer set), offer terms, fulfillment options and
// listing attributes. Discovery is a read-only buyer API, so the catalog
// doesn't change; search, filters, facets, sorting and paging run over it.

type mpdiscSeller struct{ id, name string }

type mpdiscOffer struct {
	id, name, model string // model: USAGE, CONTRACT, BYOL or FREE
	private, trial  bool
	price           string
}

type mpdiscListing struct {
	id, productID, name, short, long string
	seller                           mpdiscSeller
	categories                       [][2]string // id, display name
	fulfillment                      []string
	models, units                    []string
	badges                           []string
	rating                           float64
	reviews                          int
	deployed                         string
	offers                           []mpdiscOffer
	offerSet                         string
	certs                            []string
	caseStudies                      int
}

var (
	mpdiscAcme   = mpdiscSeller{"seller-acme-analytics", "Acme Analytics"}
	mpdiscShield = mpdiscSeller{"seller-shield-systems", "Shield Systems"}
	mpdiscNorth  = mpdiscSeller{"seller-northwind", "Northwind Consulting"}
	// mpdiscEpoch is when every catalog offer became available.
	mpdiscEpoch = time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
)

var mpdiscCatalog = []mpdiscListing{
	{id: "listing-obs-0001", productID: "prod-obs-0001", name: "Stackyard Observability Cloud",
		short:  "Metrics, logs and traces for cloud workloads in one SaaS console.",
		long:   "Observability Cloud collects metrics, logs and traces from AWS accounts and correlates them in one console with alerting and dashboards.",
		seller: mpdiscAcme, categories: [][2]string{{"monitoring", "Monitoring"}, {"devops", "DevOps"}},
		fulfillment: []string{"SAAS"}, models: []string{"CONTRACT", "USAGE"}, units: []string{"USERS"},
		badges: []string{"DEPLOYED_ON_AWS", "QUICK_LAUNCH"}, rating: 4.6, reviews: 120, deployed: "DEPLOYED",
		offers: []mpdiscOffer{{id: "offer-obs-public", name: "Observability Cloud annual", model: "CONTRACT", price: "12000.00"},
			{id: "offer-obs-private", name: "Observability Cloud private pricing", model: "USAGE", private: true, price: "0.08"}},
		offerSet: "offerset-obs-0001", certs: []string{"SOC2", "ISO27001"}, caseStudies: 1},
	{id: "listing-sec-0001", productID: "prod-sec-0001", name: "Hardened Linux Server",
		short:  "CIS-hardened Amazon Linux image with intrusion detection.",
		long:   "A CIS Level 2 hardened Linux AMI with host intrusion detection, audit logging and automatic security patching.",
		seller: mpdiscShield, categories: [][2]string{{"security", "Security"}, {"operating-systems", "Operating Systems"}},
		fulfillment: []string{"AMAZON_MACHINE_IMAGE"}, models: []string{"USAGE"}, units: []string{"HOSTS"},
		badges: []string{"FREE_TRIAL", "AWS_FREE_TIER"}, rating: 4.2, reviews: 48, deployed: "DEPLOYED",
		offers: []mpdiscOffer{{id: "offer-sec-public", name: "Hardened Linux Server hourly", model: "USAGE", trial: true, price: "0.04"}},
		certs:  []string{"FIPS140"}},
	{id: "listing-k8s-0001", productID: "prod-k8s-0001", name: "Kube Cost Controller",
		short:  "Kubernetes cost allocation and rightsizing for Amazon EKS.",
		long:   "Kube Cost Controller attributes cluster spend to namespaces and workloads and recommends requests and limits for Amazon EKS.",
		seller: mpdiscAcme, categories: [][2]string{{"devops", "DevOps"}, {"cost-management", "Cost Management"}},
		fulfillment: []string{"CONTAINER"}, models: []string{"FREE"}, units: []string{"UNITS"},
		badges: []string{"DEPLOYED_ON_AWS"}, rating: 4.8, reviews: 310, deployed: "DEPLOYED",
		offers: []mpdiscOffer{{id: "offer-k8s-public", name: "Kube Cost Controller community", model: "FREE", price: "0.00"}}},
	{id: "listing-mig-0001", productID: "prod-mig-0001", name: "Cloud Migration Assessment",
		short:  "A fixed-scope assessment of workloads for migration to AWS.",
		long:   "Northwind consultants inventory your estate, group applications into migration waves and deliver a business case and plan.",
		seller: mpdiscNorth, categories: [][2]string{{"migration", "Migration"}, {"professional-services", "Professional Services"}},
		fulfillment: []string{"PROFESSIONAL_SERVICES"}, models: []string{"BYOL"}, units: []string{"UNITS"},
		rating: 4.0, reviews: 12, deployed: "NOT_APPLICABLE",
		offers:      []mpdiscOffer{{id: "offer-mig-public", name: "Migration assessment engagement", model: "BYOL", price: "0.00"}},
		caseStudies: 2},
}

var mpdiscDisplay = map[string]string{
	"SAAS": "SaaS", "AMAZON_MACHINE_IMAGE": "Amazon Machine Image", "CONTAINER": "Container image",
	"PROFESSIONAL_SERVICES": "Professional services", "USAGE": "Usage-based", "CONTRACT": "Contract", "BYOL": "Bring your own license",
	"FREE": "Free", "USERS": "Users", "HOSTS": "Hosts", "UNITS": "Units", "DEPLOYED_ON_AWS": "Deployed on AWS",
	"QUICK_LAUNCH": "Quick Launch", "FREE_TRIAL": "Free trial", "AWS_FREE_TIER": "AWS Free Tier", "DEPLOYED": "Deployed on AWS",
	"NOT_DEPLOYED": "Not deployed on AWS", "NOT_APPLICABLE": "Not applicable", "SOC2": "SOC 2 Type II", "ISO27001": "ISO/IEC 27001",
	"FIPS140": "FIPS 140-3", "PRIVATE_PRICING": "Private pricing",
}

func mpdiscName(v string) string {
	if d, ok := mpdiscDisplay[v]; ok {
		return d
	}
	return v
}

func mpdiscSellerOut(s mpdiscSeller) map[string]any {
	return map[string]any{"sellerProfileId": s.id, "displayName": s.name}
}

func mpdiscTyped(items []string, typeKey string) []any {
	out := make([]any, 0, len(items))
	for _, v := range items {
		out = append(out, map[string]any{typeKey: v, "displayName": mpdiscName(v)})
	}
	return out
}

func mpdiscCategories(l *mpdiscListing) []any {
	out := make([]any, 0, len(l.categories))
	for _, c := range l.categories {
		out = append(out, map[string]any{"categoryId": c[0], "displayName": c[1]})
	}
	return out
}

func mpdiscProductRef(l *mpdiscListing) map[string]any {
	return map[string]any{"productId": l.productID, "productName": l.name, "manufacturer": mpdiscSellerOut(l.seller)}
}

func mpdiscReview(l *mpdiscListing) map[string]any {
	return map[string]any{"reviewSourceSummaries": []any{map[string]any{"sourceName": "AWS Marketplace", "sourceId": "AWS_MARKETPLACE",
		"averageRating": strconv.FormatFloat(l.rating, 'f', 1, 64), "totalReviews": l.reviews}}}
}

func mpdiscLogo(l *mpdiscListing) string {
	return "https://marketplace.example.com/logos/" + l.productID + ".png"
}

func mpdiscFind(match func(*mpdiscListing) bool) *mpdiscListing {
	for i := range mpdiscCatalog {
		if match(&mpdiscCatalog[i]) {
			return &mpdiscCatalog[i]
		}
	}
	return nil
}

func mpdiscOfferOf(id string) (*mpdiscListing, *mpdiscOffer) {
	for i := range mpdiscCatalog {
		for j := range mpdiscCatalog[i].offers {
			if mpdiscCatalog[i].offers[j].id == id {
				return &mpdiscCatalog[i], &mpdiscCatalog[i].offers[j]
			}
		}
	}
	return nil, nil
}

func mpdiscNotFound(kind, id string) *pcbenErr {
	return pcbenNotFound("%s %s was not found", kind, id)
}

func mpdiscEngagements(l *mpdiscListing) []any {
	out := []any{map[string]any{"engagementType": "BUY_NOW", "contentType": "LINK",
		"value": "https://marketplace.example.com/procurement/" + l.productID}}
	if l.offerSet != "" {
		out = append(out, map[string]any{"engagementType": "REQUEST_FOR_PRIVATE_OFFER", "contentType": "LINK",
			"value": "https://marketplace.example.com/private-offer/" + l.productID})
	}
	return out
}

func mpdiscProductBody(l *mpdiscListing) map[string]any {
	return map[string]any{
		"catalog": "AWSMarketplace", "shortDescription": l.short, "longDescription": l.long, "logoThumbnailUrl": mpdiscLogo(l),
		"fulfillmentOptionSummaries": mpdiscTyped(l.fulfillment, "fulfillmentOptionType"), "categories": mpdiscCategories(l),
		"highlights":       []any{l.short},
		"promotionalMedia": []any{map[string]any{"embeddedImage": map[string]any{"title": l.name, "url": mpdiscLogo(l)}}},
		"resources": []any{map[string]any{"resourceType": "MANUFACTURER_SUPPORT", "contentType": "EMAIL",
			"value": "support@" + strings.TrimPrefix(l.seller.id, "seller-") + ".example.com", "displayName": "Support"}},
		"sellerEngagements": mpdiscEngagements(l), "purchaseIndicators": []any{},
	}
}

func mpdiscGetListing(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "listingId")
	l := mpdiscFind(func(l *mpdiscListing) bool { return l.id == id })
	if l == nil {
		return nil, mpdiscNotFound("listing", id)
	}
	out := mpdiscProductBody(l)
	var entities []any
	for _, o := range l.offers {
		if !o.private {
			entities = append(entities, map[string]any{"product": mpdiscProductRef(l),
				"offer": map[string]any{"offerId": o.id, "offerName": o.name, "sellerOfRecord": mpdiscSellerOut(l.seller)}})
		}
	}
	for k, v := range map[string]any{"locale": mpdiscLocale(in), "listingId": l.id, "listingName": l.name,
		"associatedEntities": entities, "badges": mpdiscTyped(l.badges, "badgeType"),
		"pricingModels": mpdiscTyped(l.models, "pricingModelType"), "pricingUnits": mpdiscTyped(l.units, "pricingUnitType"),
		"publisher": mpdiscSellerOut(l.seller), "reviewSummary": mpdiscReview(l),
		"useCases": []any{map[string]any{"useCase": map[string]any{"description": l.short, "displayName": l.categories[0][1], "value": l.categories[0][0]}}},
	} {
		out[k] = v
	}
	return out, nil
}

func mpdiscGetProduct(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "productId")
	l := mpdiscFind(func(l *mpdiscListing) bool { return l.productID == id })
	if l == nil {
		return nil, mpdiscNotFound("product", id)
	}
	out := mpdiscProductBody(l)
	for k, v := range map[string]any{"locale": mpdiscLocale(in), "productId": l.productID, "productName": l.name,
		"manufacturer": mpdiscSellerOut(l.seller), "deployedOnAws": l.deployed, "listingId": l.id} {
		out[k] = v
	}
	return out, nil
}

func mpdiscOfferBadges(o *mpdiscOffer) []any {
	if o.private {
		return mpdiscTyped([]string{"PRIVATE_PRICING"}, "badgeType")
	}
	return []any{}
}

func mpdiscGetOffer(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "offerId")
	l, o := mpdiscOfferOf(id)
	if o == nil {
		return nil, mpdiscNotFound("offer", id)
	}
	entity := map[string]any{"product": mpdiscProductRef(l)}
	if o.private && l.offerSet != "" {
		entity["offerSet"] = map[string]any{"offerSetId": l.offerSet, "sellerOfRecord": mpdiscSellerOut(l.seller)}
	}
	return map[string]any{"locale": mpdiscLocale(in), "offerId": o.id, "catalog": "AWSMarketplace", "offerName": o.name,
		"availableFromTime": pcbenEpoch(mpdiscEpoch), "sellerOfRecord": mpdiscSellerOut(l.seller),
		"associatedEntities": []any{entity}, "agreementProposalId": "agp-" + o.id,
		"pricingModel": map[string]any{"pricingModelType": o.model, "displayName": mpdiscName(o.model)},
		"badges":       mpdiscOfferBadges(o)}, nil
}

func mpdiscGetOfferSet(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "offerSetId")
	l := mpdiscFind(func(l *mpdiscListing) bool { return l.offerSet != "" && l.offerSet == id })
	if l == nil {
		return nil, mpdiscNotFound("offer set", id)
	}
	var entities []any
	for _, o := range l.offers {
		if o.private {
			entities = append(entities, map[string]any{"product": mpdiscProductRef(l),
				"offer": map[string]any{"offerId": o.id, "offerName": o.name, "sellerOfRecord": mpdiscSellerOut(l.seller)}})
		}
	}
	return map[string]any{"locale": mpdiscLocale(in), "offerSetId": id, "catalog": "AWSMarketplace",
		"offerSetName": l.name + " private offers", "availableFromTime": pcbenEpoch(mpdiscEpoch),
		"buyerNotes": "Private pricing negotiated with " + l.seller.name + ".", "sellerOfRecord": mpdiscSellerOut(l.seller),
		"badges": mpdiscTyped([]string{"PRIVATE_PRICING"}, "badgeType"), "associatedEntities": entities}, nil
}

// mpdiscTerms are an offer's terms: legal, support and validity, plus the
// pricing term of its model and a free trial when it has one.
func mpdiscTerms(l *mpdiscListing, o *mpdiscOffer) []any {
	unit := l.units[0]
	grant := []any{map[string]any{"dimensionKey": strings.ToLower(unit), "displayName": mpdiscName(unit), "unit": unit, "maxQuantity": 100}}
	terms := []any{
		map[string]any{"legalTerm": map[string]any{"id": o.id + "-legal", "type": "LegalTerm", "documents": []any{
			map[string]any{"type": "StandardEula", "url": "https://marketplace.example.com/eula/standard", "version": "2025-01"}}}},
		map[string]any{"supportTerm": map[string]any{"id": o.id + "-support", "type": "SupportTerm",
			"refundPolicy": "Refunds within 30 days of purchase on request to " + l.seller.name + "."}},
		map[string]any{"validityTerm": map[string]any{"id": o.id + "-validity", "type": "ValidityTerm", "agreementDuration": "P12M"}},
	}
	switch o.model {
	case "CONTRACT":
		terms = append(terms, map[string]any{"fixedUpfrontPricingTerm": map[string]any{"id": o.id + "-upfront",
			"type": "FixedUpfrontPricingTerm", "currencyCode": "USD", "duration": "P12M", "price": o.price, "grants": grant}})
	case "USAGE", "FREE":
		terms = append(terms, map[string]any{"usageBasedPricingTerm": map[string]any{"id": o.id + "-usage",
			"type": "UsageBasedPricingTerm", "currencyCode": "USD", "rateCards": []any{map[string]any{"rateCard": []any{
				map[string]any{"dimensionKey": strings.ToLower(unit), "displayName": mpdiscName(unit) + " per hour",
					"unit": unit, "price": o.price, "regionalPrices": []any{}}}}}}})
	case "BYOL":
		terms = append(terms, map[string]any{"byolPricingTerm": map[string]any{"id": o.id + "-byol", "type": "ByolPricingTerm"}})
	}
	if o.trial {
		terms = append(terms, map[string]any{"freeTrialPricingTerm": map[string]any{"id": o.id + "-trial",
			"type": "FreeTrialPricingTerm", "duration": "P30D", "grants": grant}})
	}
	return terms
}

func mpdiscGetOfferTerms(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "offerId")
	l, o := mpdiscOfferOf(id)
	if o == nil {
		return nil, mpdiscNotFound("offer", id)
	}
	terms := mpdiscTerms(l, o)
	start, end, next, err := mpdiscPage(in, len(terms), 25)
	if err != nil {
		return nil, err
	}
	return map[string]any{"locale": mpdiscLocale(in), "offerTerms": terms[start:end], "nextToken": next}, nil
}

func mpdiscFulfillmentOption(l *mpdiscListing, typ string, n int) map[string]any {
	base := map[string]any{"fulfillmentOptionId": "fo-" + l.productID + "-" + strconv.Itoa(n), "fulfillmentOptionType": typ,
		"fulfillmentOptionDisplayName": mpdiscName(typ)}
	switch typ {
	case "SAAS":
		base["fulfillmentUrl"] = "https://marketplace.example.com/saas/" + l.productID
		base["quickLaunch"] = "ENABLED"
		base["deploymentTemplates"] = []any{}
		return map[string]any{"saasFulfillmentOption": base}
	case "AMAZON_MACHINE_IMAGE":
		base["fulfillmentOptionName"] = l.name
		base["fulfillmentOptionVersion"] = "2026.01"
		base["architecture"] = "x86_64"
		base["operatingSystems"] = []any{map[string]any{"operatingSystemFamilyName": "Linux", "operatingSystemName": "Amazon Linux", "operatingSystemVersion": "2023"}}
		base["recommendation"] = map[string]any{"instanceType": "t3.medium"}
		return map[string]any{"amazonMachineImageFulfillmentOption": base}
	case "CONTAINER":
		base["fulfillmentOptionName"] = l.name
		base["fulfillmentOptionVersion"] = "1.4.0"
		base["awsSupportedServices"] = []any{map[string]any{"supportedServiceType": "EKS", "displayName": "Amazon EKS", "description": "Runs on Amazon EKS."}}
		return map[string]any{"containerFulfillmentOption": base}
	}
	return map[string]any{"professionalServicesFulfillmentOption": base}
}

func mpdiscListFulfillmentOptions(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "productId")
	l := mpdiscFind(func(l *mpdiscListing) bool { return l.productID == id })
	if l == nil {
		return nil, mpdiscNotFound("product", id)
	}
	opts := make([]any, 0, len(l.fulfillment))
	for i, typ := range l.fulfillment {
		opts = append(opts, mpdiscFulfillmentOption(l, typ, i+1))
	}
	start, end, next, err := mpdiscPage(in, len(opts), 50)
	if err != nil {
		return nil, err
	}
	return map[string]any{"locale": mpdiscLocale(in), "fulfillmentOptions": opts[start:end], "nextToken": next}, nil
}

func mpdiscListListingAttributes(in map[string]any) (map[string]any, *pcbenErr) {
	id := pcbenStr(in, "listingId")
	l := mpdiscFind(func(l *mpdiscListing) bool { return l.id == id })
	if l == nil {
		return nil, mpdiscNotFound("listing", id)
	}
	types := pcbenStrings(in, "attributeTypes")
	var attrs []any
	if pcbenContains(types, "CASE_STUDY") {
		for i := 1; i <= l.caseStudies; i++ {
			attrs = append(attrs, map[string]any{"caseStudy": map[string]any{"caseStudyId": l.productID + "-cs-" + strconv.Itoa(i),
				"caseStudyName": l.name + " customer story " + strconv.Itoa(i), "shortDescription": l.short,
				"engagementDates": map[string]any{"startDate": pcbenEpoch(mpdiscEpoch)}}})
		}
	}
	if pcbenContains(types, "TRUST_CENTER_CERTIFICATION") {
		for _, c := range l.certs {
			attrs = append(attrs, map[string]any{"trustCenterCertification": map[string]any{"certificationType": c,
				"displayName": mpdiscName(c), "logoUrl": "https://marketplace.example.com/certs/" + strings.ToLower(c) + ".png"}})
		}
	}
	if pcbenContains(types, "TRUST_CENTER_FAQ") && len(l.certs) > 0 {
		attrs = append(attrs, map[string]any{"trustCenterFaq": map[string]any{"question": "Is customer data encrypted at rest?",
			"answer": "Yes, with AES-256 keys held in AWS KMS.", "subjectArea": "Data protection"}})
	}
	start, end, next, err := mpdiscPage(in, len(attrs), 50)
	if err != nil {
		return nil, err
	}
	return map[string]any{"locale": mpdiscLocale(in), "listingAttributes": append([]any{}, attrs[start:end]...), "nextToken": next}, nil
}

// mpdiscFilterMatch reports whether every filter (OR within its values) holds;
// value reads a listing's values for a filter type.
func mpdiscFilterMatch(filters []any, values func(typ string) []string) bool {
	for _, f := range filters {
		fm, _ := f.(map[string]any)
		typ, want := pcbenStr(fm, "filterType"), pcbenStrings(fm, "filterValues")
		if !pcbenAnyOf(want, values(typ)) {
			return false
		}
	}
	return true
}

func mpdiscListPurchaseOptions(in map[string]any) (map[string]any, *pcbenErr) {
	var opts []any
	for i := range mpdiscCatalog {
		l := &mpdiscCatalog[i]
		add := func(id, typ, name string, private bool, entities []any, badges []any) {
			visibility := "PUBLIC"
			if private {
				visibility = "PRIVATE"
			}
			if !mpdiscFilterMatch(pcbenList(in, "filters"), func(ft string) []string {
				return map[string][]string{"PRODUCT_ID": {l.productID}, "SELLER_OF_RECORD_PROFILE_ID": {l.seller.id},
					"PURCHASE_OPTION_TYPE": {typ}, "VISIBILITY_SCOPE": {visibility}, "AVAILABILITY_STATUS": {"AVAILABLE"}}[ft]
			}) {
				return
			}
			opts = append(opts, map[string]any{"purchaseOptionId": id, "catalog": "AWSMarketplace", "purchaseOptionType": typ,
				"purchaseOptionName": name, "availableFromTime": pcbenEpoch(mpdiscEpoch), "sellerOfRecord": mpdiscSellerOut(l.seller),
				"badges": badges, "associatedEntities": entities})
		}
		var setEntities []any
		for j := range l.offers {
			o := &l.offers[j]
			entity := map[string]any{"product": mpdiscProductRef(l), "offer": map[string]any{"offerId": o.id, "offerName": o.name,
				"sellerOfRecord": mpdiscSellerOut(l.seller)}}
			add(o.id, "OFFER", o.name, o.private, []any{entity}, mpdiscOfferBadges(o))
			if o.private {
				setEntities = append(setEntities, entity)
			}
		}
		if l.offerSet != "" {
			add(l.offerSet, "OFFERSET", l.name+" private offers", true, setEntities, mpdiscTyped([]string{"PRIVATE_PRICING"}, "badgeType"))
		}
	}
	start, end, next, err := mpdiscPage(in, len(opts), 100)
	if err != nil {
		return nil, err
	}
	return map[string]any{"purchaseOptions": append([]any{}, opts[start:end]...), "nextToken": next}, nil
}

// mpdiscValues are a listing's values for a search filter or facet type.
func mpdiscValues(l *mpdiscListing, typ string) []string {
	switch typ {
	case "CATEGORY":
		var out []string
		for _, c := range l.categories {
			out = append(out, c[0])
		}
		return out
	case "PUBLISHER":
		return []string{l.seller.id}
	case "FULFILLMENT_OPTION_TYPE":
		return l.fulfillment
	case "PRICING_MODEL":
		return l.models
	case "PRICING_UNIT":
		return l.units
	case "DEPLOYED_ON_AWS":
		return []string{l.deployed}
	case "NUMBER_OF_PRODUCTS":
		return []string{"1"}
	case "CERTIFICATES":
		return l.certs
	case "PRODUCT_ID":
		return []string{l.productID}
	case "TRUST_CENTER":
		if len(l.certs) > 0 {
			return []string{"true"}
		}
		return []string{"false"}
	case "SELLER_ENGAGEMENT":
		if l.offerSet != "" {
			return []string{"BUY_NOW", "REQUEST_FOR_PRIVATE_OFFER"}
		}
		return []string{"BUY_NOW"}
	case "AVERAGE_CUSTOMER_RATING":
		var out []string
		for r := 1; r <= int(l.rating); r++ {
			out = append(out, strconv.Itoa(r))
		}
		return out
	}
	return nil
}

// mpdiscSearch returns the listings that match the search text and filters.
func mpdiscSearch(in map[string]any) ([]*mpdiscListing, *pcbenErr) {
	text := strings.ToLower(strings.TrimSpace(pcbenStr(in, "searchText")))
	var out []*mpdiscListing
	for i := range mpdiscCatalog {
		l := &mpdiscCatalog[i]
		hay := strings.ToLower(strings.Join([]string{l.name, l.short, l.long, l.seller.name}, " "))
		for _, c := range l.categories {
			hay += " " + strings.ToLower(c[1])
		}
		if text != "" && !strings.Contains(hay, text) {
			continue
		}
		ok := true
		for _, f := range pcbenList(in, "filters") {
			fm, _ := f.(map[string]any)
			typ, want := pcbenStr(fm, "filterType"), pcbenStrings(fm, "filterValues")
			switch typ {
			case "MIN_AVERAGE_CUSTOMER_RATING", "MAX_AVERAGE_CUSTOMER_RATING":
				if len(want) != 1 {
					return nil, mpdiscInvalid("%s takes exactly one value", typ)
				}
				bound, err := strconv.ParseFloat(want[0], 64)
				if err != nil {
					return nil, mpdiscInvalid("%s must be a number", typ)
				}
				if (typ == "MIN_AVERAGE_CUSTOMER_RATING" && l.rating < bound) || (typ == "MAX_AVERAGE_CUSTOMER_RATING" && l.rating > bound) {
					ok = false
				}
			default:
				if !pcbenAnyOf(want, mpdiscValues(l, typ)) {
					ok = false
				}
			}
		}
		if ok {
			out = append(out, l)
		}
	}
	return out, nil
}

func mpdiscSearchListings(in map[string]any) (map[string]any, *pcbenErr) {
	found, err := mpdiscSearch(in)
	if err != nil {
		return nil, err
	}
	text := strings.ToLower(pcbenStr(in, "searchText"))
	desc := pcbenStr(in, "sortOrder") != "ASCENDING"
	byRating := pcbenStr(in, "sortBy") == "AVERAGE_CUSTOMER_RATING"
	score := func(l *mpdiscListing) float64 {
		if byRating {
			return l.rating
		}
		if text != "" && strings.Contains(strings.ToLower(l.name), text) {
			return 2
		}
		return 1
	}
	sort.SliceStable(found, func(i, j int) bool {
		a, b := score(found[i]), score(found[j])
		if a != b {
			return (a > b) == desc
		}
		return found[i].id < found[j].id
	})
	start, end, next, perr := mpdiscPage(in, len(found), 25)
	if perr != nil {
		return nil, perr
	}
	items := make([]any, 0, end-start)
	for _, l := range found[start:end] {
		item := map[string]any{"listingId": l.id, "listingName": l.name, "publisher": mpdiscSellerOut(l.seller),
			"fulfillmentOptionSummaries": mpdiscTyped(l.fulfillment, "fulfillmentOptionType"), "catalog": "AWSMarketplace",
			"shortDescription": l.short, "logoThumbnailUrl": mpdiscLogo(l), "categories": mpdiscCategories(l),
			"badges": mpdiscTyped(l.badges, "badgeType"), "reviewSummary": mpdiscReview(l),
			"pricingModels": mpdiscTyped(l.models, "pricingModelType"), "pricingUnits": mpdiscTyped(l.units, "pricingUnitType"),
			"associatedEntities": []any{map[string]any{"product": mpdiscProductRef(l)}}, "sellerEngagements": mpdiscEngagements(l),
			"caseStudiesSummary": map[string]any{"caseStudyCount": l.caseStudies}}
		if len(l.certs) > 0 {
			var certs []any
			for _, c := range l.certs {
				certs = append(certs, map[string]any{"certificationType": c, "displayName": mpdiscName(c),
					"logoUrl": "https://marketplace.example.com/certs/" + strings.ToLower(c) + ".png"})
			}
			item["trustCenterSummary"] = map[string]any{"sourceSummaries": []any{}, "certificationSummaries": certs,
				"totalCertificationCount": len(certs)}
		}
		items = append(items, item)
	}
	return map[string]any{"totalResults": len(found), "listingSummaries": items, "nextToken": next}, nil
}

var mpdiscFacetTypes = []string{"AVERAGE_CUSTOMER_RATING", "CATEGORY", "PUBLISHER", "FULFILLMENT_OPTION_TYPE", "PRICING_MODEL",
	"PRICING_UNIT", "DEPLOYED_ON_AWS", "NUMBER_OF_PRODUCTS", "CERTIFICATES", "SPECIALIZATION", "SPECIALIZATION_CATEGORY",
	"SELLER_ENGAGEMENT", "TRUST_CENTER"}

func mpdiscSearchFacets(in map[string]any) (map[string]any, *pcbenErr) {
	found, err := mpdiscSearch(in)
	if err != nil {
		return nil, err
	}
	if pcbenStr(in, "nextToken") != "" {
		if _, _, _, perr := mpdiscPage(in, 0, 1); perr != nil {
			return nil, perr
		}
	}
	types := pcbenStrings(in, "facetTypes")
	if len(types) == 0 {
		types = mpdiscFacetTypes
	}
	facets := map[string]any{}
	for _, typ := range types {
		counts := map[string]int{}
		names := map[string]string{}
		for _, l := range found {
			for _, v := range mpdiscValues(l, typ) {
				counts[v]++
				names[v] = mpdiscName(v)
			}
			if typ == "CATEGORY" {
				for _, c := range l.categories {
					names[c[0]] = c[1]
				}
			}
			if typ == "PUBLISHER" {
				names[l.seller.id] = l.seller.name
			}
			if typ == "AVERAGE_CUSTOMER_RATING" {
				for v := range counts {
					names[v] = v + " stars & up"
				}
			}
		}
		keys := make([]string, 0, len(counts))
		for k := range counts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		values := make([]any, 0, len(keys))
		for _, k := range keys {
			values = append(values, map[string]any{"value": k, "displayName": names[k], "count": counts[k]})
		}
		facets[typ] = values
	}
	return map[string]any{"totalResults": len(found), "listingFacets": facets}, nil
}
