package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPricingStage1Catalog(t *testing.T) {
	_, ts := newC9TestServer(t)
	svcs := c9OK(t, ts, prcAPI, "DescribeServices", `{"ServiceCode":"AmazonEC2"}`)["Services"].([]any)
	if len(svcs) != 1 || !strings.Contains(strings.Join(c9Strings(svcs[0].(map[string]any), "AttributeNames"), ","), "instanceType") {
		t.Fatalf("services: %v", svcs)
	}
	vals := c9OK(t, ts, prcAPI, "GetAttributeValues", `{"ServiceCode":"AmazonEC2","AttributeName":"instanceType","MaxResults":2}`)
	if len(vals["AttributeValues"].([]any)) != 2 || vals["NextToken"] == nil {
		t.Fatalf("values: %v", vals)
	}
	if code := c9Fail(t, ts, prcAPI, "GetAttributeValues", `{"ServiceCode":"AmazonNope","AttributeName":"x"}`, http.StatusBadRequest); code != "NotFoundException" {
		t.Fatalf("unknown service: %s", code)
	}
	prods := c9OK(t, ts, prcAPI, "GetProducts", `{"ServiceCode":"AmazonEC2","Filters":[`+
		`{"Type":"TERM_MATCH","Field":"instanceType","Value":"t3.micro"},{"Type":"ANY_OF","Field":"regionCode","Value":"us-east-1, eu-west-1"},`+
		`{"Type":"NONE_OF","Field":"operatingSystem","Value":"Windows"}]}`)["PriceList"].([]any)
	if len(prods) != 2 {
		t.Fatalf("products: %d", len(prods))
	}
	prices := map[string]string{}
	for _, p := range prods {
		var doc map[string]any
		if err := json.Unmarshal([]byte(p.(string)), &doc); err != nil {
			t.Fatal(err)
		}
		attrs := doc["product"].(map[string]any)["attributes"].(map[string]any)
		for _, term := range doc["terms"].(map[string]any)["OnDemand"].(map[string]any) {
			for _, dim := range term.(map[string]any)["priceDimensions"].(map[string]any) {
				prices[attrs["regionCode"].(string)] = dim.(map[string]any)["pricePerUnit"].(map[string]any)["USD"].(string)
			}
		}
	}
	if prices["us-east-1"] != "0.0104000000" || prices["eu-west-1"] != "0.0114400000" {
		t.Fatalf("prices: %v", prices)
	}
	if code := c9Fail(t, ts, prcAPI, "GetProducts", `{"ServiceCode":"AmazonEC2","FormatVersion":"aws_v2"}`, http.StatusBadRequest); code != "InvalidParameterException" {
		t.Fatalf("format: %s", code)
	}
}

func TestPricingStage1PriceListFiles(t *testing.T) {
	_, ts := newC9TestServer(t)
	lists := c9OK(t, ts, prcAPI, "ListPriceLists", `{"ServiceCode":"AWSLambda","EffectiveDate":1800000000,"CurrencyCode":"USD"}`)["PriceLists"].([]any)
	if len(lists) != len(prcRegions) {
		t.Fatalf("lists: %v", lists)
	}
	if old := c9OK(t, ts, prcAPI, "ListPriceLists", `{"ServiceCode":"AWSLambda","EffectiveDate":1000000000,"CurrencyCode":"USD"}`)["PriceLists"].([]any); len(old) != 0 {
		t.Fatalf("before publication: %v", old)
	}
	arn := lists[0].(map[string]any)["PriceListArn"].(string)
	if code := c9Fail(t, ts, prcAPI, "GetPriceListFileUrl", `{"PriceListArn":"`+arn+`","FileFormat":"xml"}`, http.StatusBadRequest); code != "InvalidParameterException" {
		t.Fatalf("format: %s", code)
	}
	for _, c := range []struct{ format, contentType, want string }{{"json", "application/json", `"offerCode": "AWSLambda"`}, {"csv", "text/csv", `"SKU"`}} {
		u := c9OK(t, ts, prcAPI, "GetPriceListFileUrl", `{"PriceListArn":"`+arn+`","FileFormat":"`+c.format+`"}`)["Url"].(string)
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != c.contentType || !strings.Contains(string(body), c.want) {
			t.Fatalf("%s file: %d %s %.200s", c.format, resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
	}
	resp, err := http.Get(ts.URL + "/_stackyard/pricing/price-lists/<script>.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown file: %d", resp.StatusCode)
	}
}
