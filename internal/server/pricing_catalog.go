package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// The built-in price catalog: a few products of EC2, S3 and Lambda in three
// Regions. Everything is derived from the tables below, so SKUs, prices and
// price list files are the same on every run. Prices are held in units of
// 1e-10 USD to stay exact.

const (
	prcVersion     = "20260101000000"
	prcPublished   = "2026-01-01T00:00:00Z"
	prcOnDemand    = "JRTCKXETXF"
	prcRateSuffix  = "6YS6EN2CT7"
	prcPriceScale  = 10_000_000_000
	prcFormatAWSV1 = "aws_v1"
)

type prcRegion struct {
	code, location string
	pct            int64 // price multiplier in percent
}

var prcRegions = []prcRegion{
	{"us-east-1", "US East (N. Virginia)", 100},
	{"us-west-2", "US West (Oregon)", 100},
	{"eu-west-1", "EU (Ireland)", 110},
}

type prcProduct struct {
	sku, service, family, unit, desc string
	attrs                            map[string]string
	price                            int64 // 1e-10 USD per unit
}

type prcCatalog struct {
	services map[string][]*prcProduct // service code -> products sorted by SKU
}

func prcSKU(attrs map[string]string) string {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s;", k, attrs[k])
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))[:16])
}

var prcLoad = sync.OnceValue(func() *prcCatalog {
	cat := &prcCatalog{services: map[string][]*prcProduct{}}
	add := func(service, family, unit, desc string, base int64, attrs map[string]string) {
		for _, r := range prcRegions {
			a := map[string]string{"servicecode": service, "regionCode": r.code, "location": r.location, "locationType": "AWS Region"}
			for k, v := range attrs {
				a[k] = v
			}
			p := &prcProduct{service: service, family: family, unit: unit, desc: desc, attrs: a, price: base * r.pct / 100}
			p.sku = prcSKU(a)
			cat.services[service] = append(cat.services[service], p)
		}
	}
	for _, it := range []struct {
		typ, vcpu, mem string
		price          int64
	}{
		{"t3.micro", "2", "1 GiB", 104_000_000}, {"t3.small", "2", "2 GiB", 208_000_000},
		{"m5.large", "2", "8 GiB", 960_000_000}, {"c5.xlarge", "4", "8 GiB", 1_700_000_000},
	} {
		for _, os := range []struct {
			name  string
			extra int64
		}{{"Linux", 0}, {"Windows", 460_000_000}} {
			add("AmazonEC2", "Compute Instance", "Hrs", fmt.Sprintf("$ per On Demand %s %s Instance Hour", os.name, it.typ), it.price+os.extra, map[string]string{
				"instanceType": it.typ, "vcpu": it.vcpu, "memory": it.mem, "operatingSystem": os.name, "tenancy": "Shared",
				"usagetype": "BoxUsage:" + it.typ, "operation": "RunInstances",
			})
		}
	}
	for _, sc := range []struct {
		class, volume, usage string
		price                int64
	}{
		{"General Purpose", "Standard", "TimedStorage-ByteHrs", 230_000_000},
		{"Infrequent Access", "Standard - Infrequent Access", "TimedStorage-SIA-ByteHrs", 125_000_000},
		{"Archive Instant Retrieval", "Glacier Instant Retrieval", "TimedStorage-GIR-ByteHrs", 40_000_000},
	} {
		add("AmazonS3", "Storage", "GB-Mo", "$ per GB-Month of "+sc.volume+" storage", sc.price, map[string]string{
			"storageClass": sc.class, "volumeType": sc.volume, "usagetype": sc.usage,
		})
	}
	add("AWSLambda", "Serverless", "Lambda-GB-Second", "$ per Lambda GB-second", 166_667, map[string]string{
		"group": "AWS-Lambda-Duration", "usagetype": "Lambda-GB-Second", "operation": "Invoke",
	})
	add("AWSLambda", "Serverless", "Requests", "$ per Lambda request", 2_000, map[string]string{
		"group": "AWS-Lambda-Requests", "usagetype": "Request", "operation": "Invoke",
	})
	for _, list := range cat.services {
		sort.Slice(list, func(i, j int) bool { return list[i].sku < list[j].sku })
	}
	return cat
})

func prcPrice(v int64) string { return fmt.Sprintf("%d.%010d", v/prcPriceScale, v%prcPriceScale) }

// attributeNames lists a service's attribute names, sorted.
func (c *prcCatalog) attributeNames(service string) []string {
	set := map[string]bool{}
	for _, p := range c.services[service] {
		for k := range p.attrs {
			set[k] = true
		}
	}
	return billSortedKeys(set)
}

func (c *prcCatalog) serviceCodes() []string { return billSortedKeys(c.services) }

// document is the product's GetProducts / price list entry.
func (p *prcProduct) document() map[string]any {
	attrs := map[string]any{}
	for k, v := range p.attrs {
		attrs[k] = v
	}
	term := p.sku + "." + prcOnDemand
	rate := term + "." + prcRateSuffix
	return map[string]any{
		"product":     map[string]any{"productFamily": p.family, "attributes": attrs, "sku": p.sku},
		"serviceCode": p.service,
		"terms": map[string]any{"OnDemand": map[string]any{term: map[string]any{
			"priceDimensions": map[string]any{rate: map[string]any{
				"unit": p.unit, "endRange": "Inf", "description": p.desc, "appliesTo": []any{}, "rateCode": rate,
				"beginRange": "0", "pricePerUnit": map[string]any{"USD": prcPrice(p.price)},
			}},
			"sku": p.sku, "effectiveDate": prcPublished, "offerTermCode": prcOnDemand, "termAttributes": map[string]any{},
		}}},
		"version": prcVersion, "publicationDate": prcPublished,
	}
}

// field reads a filterable field of p.
func (p *prcProduct) field(name string) (string, bool) {
	switch strings.ToLower(name) {
	case "servicecode":
		return p.service, true
	case "sku":
		return p.sku, true
	case "productfamily":
		return p.family, true
	}
	v, ok := p.attrs[name]
	return v, ok
}

// prcMatch applies one GetProducts filter.
func prcMatch(p *prcProduct, typ, field, value string) bool {
	got, ok := p.field(field)
	if !ok {
		return false
	}
	list := func() []string {
		parts := strings.Split(value, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		return parts
	}
	switch typ {
	case "CONTAINS":
		return strings.Contains(strings.ToLower(got), strings.ToLower(value))
	case "ANY_OF", "NONE_OF":
		hit := false
		for _, v := range list() {
			hit = hit || strings.EqualFold(got, v)
		}
		return hit == (typ == "ANY_OF")
	}
	return strings.EqualFold(got, value) // TERM_MATCH, EQUALS
}

// prcListFile names the price list of service in region.
func prcListFile(service, region string) string { return service + "_" + region }

func prcListARN(service, region string) string {
	return "arn:aws:pricing:::price-list/aws/" + service + "/USD/" + prcVersion + "/" + region
}

// prcFileBody renders a price list file as JSON or CSV.
func (c *prcCatalog) fileBody(service, region, format string) ([]byte, bool) {
	var products []*prcProduct
	for _, p := range c.services[service] {
		if p.attrs["regionCode"] == region {
			products = append(products, p)
		}
	}
	if len(products) == 0 {
		return nil, false
	}
	if format == "csv" {
		names := c.attributeNames(service)
		var b strings.Builder
		fmt.Fprintf(&b, "\"FormatVersion\",\"v1.0\"\n\"OfferCode\",\"%s\"\n\"Version\",\"%s\"\n\"Publication Date\",\"%s\"\n", service, prcVersion, prcPublished)
		b.WriteString(`"SKU","OfferTermCode","RateCode","TermType","PriceDescription","EffectiveDate","StartingRange","EndingRange","Unit","PricePerUnit","Currency","Product Family"`)
		for _, n := range names {
			fmt.Fprintf(&b, ",%q", n)
		}
		b.WriteString("\n")
		for _, p := range products {
			fmt.Fprintf(&b, "%q,%q,%q,\"OnDemand\",%q,%q,\"0\",\"Inf\",%q,%q,\"USD\",%q", p.sku, prcOnDemand,
				p.sku+"."+prcOnDemand+"."+prcRateSuffix, p.desc, prcPublished, p.unit, prcPrice(p.price), p.family)
			for _, n := range names {
				fmt.Fprintf(&b, ",%q", p.attrs[n])
			}
			b.WriteString("\n")
		}
		return []byte(b.String()), true
	}
	docs, terms := map[string]any{}, map[string]any{}
	for _, p := range products {
		d := p.document()
		docs[p.sku] = d["product"]
		ot, _ := d["terms"].(map[string]any)["OnDemand"].(map[string]any)
		terms[p.sku] = ot
	}
	body, _ := json.MarshalIndent(map[string]any{
		"formatVersion": "v1.0", "disclaimer": "Stackyard built-in price list", "offerCode": service,
		"version": prcVersion, "publicationDate": prcPublished, "products": docs, "terms": map[string]any{"OnDemand": terms},
	}, "", "  ")
	return body, true
}
