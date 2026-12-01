package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Price List Service: awsJson1_1, X-Amz-Target AWSPriceListService.*,
// signed pricing, served through c9Serve (cloud9.go) ahead of the
// cost-management router. Products come from the built-in catalog
// (pricing_catalog.go); GetPriceListFileUrl hands out a URL on Stackyard
// that serves the price list as JSON or CSV. The catalog is read-only, so
// there is no store and no lock.

const prcTargetPrefix = "AWSPriceListService."

var prcAPI = &c9JSONAPI{
	prefix: prcTargetPrefix, signing: "pricing", host: "api.pricing.", contentType: "application/x-amz-json-1.1",
	invalidCode: "InvalidParameterException", model: awsmodels.PricingModel,
}

func init() {
	prcAPI.handlers = map[string]c9Handler{
		"DescribeServices":    (*Server).prcDescribeServices,
		"GetAttributeValues":  (*Server).prcGetAttributeValues,
		"GetPriceListFileUrl": (*Server).prcGetPriceListFileURL,
		"GetProducts":         (*Server).prcGetProducts,
		"ListPriceLists":      (*Server).prcListPriceLists,
	}
}

func (s *Server) handlePricingJSONRouter(w http.ResponseWriter, r *http.Request) bool {
	return s.c9Serve(w, r, prcAPI, prcOperationByName)
}

func prcInvalid(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusBadRequest, "InvalidParameterException", format, args...)
}

func prcNotFound(format string, args ...any) *c9Err {
	return c9Errorf(http.StatusBadRequest, "NotFoundException", format, args...)
}

func prcPage(in map[string]any, n, def int) (int, int, string, *c9Err) {
	return c9Page(c9Str(in, "NextToken"), n, c9Int(in, "MaxResults", def), "InvalidNextTokenException")
}

func prcFormat(in map[string]any) *c9Err {
	if v := c9Str(in, "FormatVersion"); v != "" && v != prcFormatAWSV1 {
		return prcInvalid("FormatVersion %s isn't supported; use %s.", v, prcFormatAWSV1)
	}
	return nil
}

// prcService checks a service code against the catalog.
func prcService(code string) ([]*prcProduct, *c9Err) {
	products, ok := prcLoad().services[code]
	if !ok {
		return nil, prcNotFound("Service %s doesn't exist in the price list.", code)
	}
	return products, nil
}

func (s *Server) prcDescribeServices(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	if err := prcFormat(in); err != nil {
		return nil, err
	}
	cat := prcLoad()
	want := c9Str(in, "ServiceCode")
	items := []any{}
	for _, code := range cat.serviceCodes() {
		if want == "" || want == code {
			items = append(items, map[string]any{"ServiceCode": code, "AttributeNames": c9AnyStrings(cat.attributeNames(code))})
		}
	}
	start, end, next, err := prcPage(in, len(items), 100)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Services": items[start:end], "FormatVersion": prcFormatAWSV1, "NextToken": next}, nil
}

func (s *Server) prcGetAttributeValues(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	products, err := prcService(c9Str(in, "ServiceCode"))
	if err != nil {
		return nil, err
	}
	name := c9Str(in, "AttributeName")
	set := map[string]bool{}
	for _, p := range products {
		if v, ok := p.attrs[name]; ok {
			set[v] = true
		}
	}
	values := billSortedKeys(set)
	start, end, next, perr := prcPage(in, len(values), 100)
	if perr != nil {
		return nil, perr
	}
	items := make([]any, 0, end-start)
	for _, v := range values[start:end] {
		items = append(items, map[string]any{"Value": v})
	}
	return map[string]any{"AttributeValues": items, "NextToken": next}, nil
}

func (s *Server) prcGetProducts(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	if err := prcFormat(in); err != nil {
		return nil, err
	}
	products, err := prcService(c9Str(in, "ServiceCode"))
	if err != nil {
		return nil, err
	}
	filters := c9List(in, "Filters")
	var docs []any
	for _, p := range products {
		ok := true
		for _, f := range filters {
			fm, _ := f.(map[string]any)
			ok = ok && prcMatch(p, c9Str(fm, "Type"), c9Str(fm, "Field"), c9Str(fm, "Value"))
		}
		if ok {
			raw, _ := json.Marshal(p.document())
			docs = append(docs, string(raw))
		}
	}
	start, end, next, perr := prcPage(in, len(docs), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"FormatVersion": prcFormatAWSV1, "PriceList": append([]any{}, docs[start:end]...), "NextToken": next}, nil
}

func (s *Server) prcListPriceLists(req c9Request) (map[string]any, *c9Err) {
	in := req.in
	service := c9Str(in, "ServiceCode")
	if _, ok := prcLoad().services[service]; !ok {
		return nil, c9Errorf(http.StatusBadRequest, "ResourceNotFoundException", "Service %s doesn't exist in the price list.", service)
	}
	effective, _, err := c9Time(in, "EffectiveDate")
	if err != nil {
		return nil, err
	}
	published, _ := time.Parse(time.RFC3339, prcPublished)
	region := c9Str(in, "RegionCode")
	items := []any{}
	if c9Str(in, "CurrencyCode") == "USD" && !effective.Before(published) {
		for _, r := range prcRegions {
			if region == "" || region == r.code {
				items = append(items, map[string]any{
					"PriceListArn": prcListARN(service, r.code), "RegionCode": r.code, "CurrencyCode": "USD",
					"FileFormats": []any{"json", "csv"},
				})
			}
		}
	}
	start, end, next, perr := prcPage(in, len(items), 100)
	if perr != nil {
		return nil, perr
	}
	return map[string]any{"PriceLists": items[start:end], "NextToken": next}, nil
}

var prcARNRe = regexp.MustCompile(`^arn:aws:pricing:::price-list/aws/([A-Za-z0-9]+)/USD/` + prcVersion + `/([a-z0-9-]+)$`)

func (s *Server) prcGetPriceListFileURL(req c9Request) (map[string]any, *c9Err) {
	arn := c9Str(req.in, "PriceListArn")
	format := strings.ToLower(c9Str(req.in, "FileFormat"))
	if format != "json" && format != "csv" {
		return nil, prcInvalid("FileFormat must be json or csv.")
	}
	m := prcARNRe.FindStringSubmatch(arn)
	if m == nil {
		return nil, c9Errorf(http.StatusBadRequest, "ResourceNotFoundException", "Price list %s doesn't exist.", arn)
	}
	if _, ok := prcLoad().fileBody(m[1], m[2], format); !ok {
		return nil, c9Errorf(http.StatusBadRequest, "ResourceNotFoundException", "Price list %s doesn't exist.", arn)
	}
	return map[string]any{"Url": req.base + "/_stackyard/pricing/price-lists/" + prcListFile(m[1], m[2]) + "." + format}, nil
}

var prcFileRe = regexp.MustCompile(`^([A-Za-z0-9]+)_([a-z0-9-]+)\.(json|csv)$`)

// handlePricingPriceListFile serves a price list file. Only catalog content
// is written; the file name picks the list and format.
func (s *Server) handlePricingPriceListFile(w http.ResponseWriter, r *http.Request) {
	m := prcFileRe.FindStringSubmatch(r.PathValue("file"))
	var body []byte
	ok := false
	if m != nil {
		body, ok = prcLoad().fileBody(m[1], m[2], m[3])
	}
	if !ok {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("price list not found\n"))
		return
	}
	if m[3] == "csv" {
		w.Header().Set("Content-Type", "text/csv")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
