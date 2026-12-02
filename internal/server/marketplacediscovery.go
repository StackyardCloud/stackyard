package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// AWS Marketplace Discovery: REST JSON, POST /2026-02-05/<operation>, signed
// aws-marketplace like the Marketplace Catalog API. The router claims only
// POSTs to this model's exact paths, so every other aws-marketplace request
// stays with the Marketplace router. The catalog it browses is built in
// (marketplacediscovery_catalog.go).

const mpdiscMaxBody = 64 << 10

type mpdiscHandler func(in map[string]any) (map[string]any, *pcbenErr)

var mpdiscHandlers = map[string]mpdiscHandler{
	"GetListing":             mpdiscGetListing,
	"GetOffer":               mpdiscGetOffer,
	"GetOfferSet":            mpdiscGetOfferSet,
	"GetOfferTerms":          mpdiscGetOfferTerms,
	"GetProduct":             mpdiscGetProduct,
	"ListFulfillmentOptions": mpdiscListFulfillmentOptions,
	"ListListingAttributes":  mpdiscListListingAttributes,
	"ListPurchaseOptions":    mpdiscListPurchaseOptions,
	"SearchFacets":           mpdiscSearchFacets,
	"SearchListings":         mpdiscSearchListings,
}

// mpdiscRoute returns the operation r is for, if it is Discovery traffic.
func mpdiscRoute(r *http.Request) (string, bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	switch sigV4ServiceHint(r) {
	case "aws-marketplace":
	case "":
		if !strings.HasPrefix(strings.ToLower(r.Host), "discovery-marketplace.") {
			return "", false
		}
	default:
		return "", false
	}
	path := r.URL.Path
	for _, op := range mpdiscOperations {
		if op.URI == path {
			return op.Name, true
		}
	}
	return "", false
}

func (s *Server) handleMarketplaceDiscoveryRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	op, ok := mpdiscRoute(r)
	if !ok {
		return false
	}
	if r.ContentLength < 0 || r.ContentLength > mpdiscMaxBody {
		mpdiscRespondError(w, mpdiscInvalid("request body must declare a Content-Length of at most %d bytes", mpdiscMaxBody))
		return true
	}
	if ok, status, code, msg, _ := s.validateSigV4WithService(r, "aws-marketplace"); !ok {
		mpdiscRespondError(w, &pcbenErr{status: status, code: code, msg: msg})
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, mpdiscMaxBody))
	in := map[string]any{}
	if err == nil && strings.TrimSpace(string(raw)) != "" {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		mpdiscRespondError(w, mpdiscInvalid("invalid JSON body"))
		return true
	}
	model := awsmodels.MarketplaceDiscoveryModel()
	shapes := model.Operations[op]
	if problems := model.Validate(shapes.Input, in); len(problems) > 0 {
		mpdiscRespondError(w, mpdiscInvalid("%s", strings.Join(problems, "; ")))
		return true
	}
	conformed, _ := model.Conform(shapes.Input, in).(map[string]any)
	if conformed == nil {
		conformed = map[string]any{}
	}
	out, perr := mpdiscHandlers[op](conformed)
	if perr != nil {
		mpdiscRespondError(w, perr)
		return true
	}
	if out["nextToken"] == "" {
		delete(out, "nextToken")
	}
	body, _ := json.Marshal(model.Conform(shapes.Output, out))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

func mpdiscInvalid(format string, args ...any) *pcbenErr {
	e := pcbenErrorf(http.StatusBadRequest, "ValidationException", format, args...)
	e.extra = map[string]any{"reason": "MALFORMED_REQUEST_PARAMETERS"}
	return e
}

func mpdiscRespondError(w http.ResponseWriter, e *pcbenErr) {
	payload := map[string]any{"message": e.msg}
	for k, v := range e.extra {
		payload[k] = v
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// mpdiscPage slices n items by a base64 offset token.
func mpdiscPage(in map[string]any, n, def int) (int, int, string, *pcbenErr) {
	start := 0
	if tok := pcbenStr(in, "nextToken"); tok != "" {
		raw, err := base64.StdEncoding.DecodeString(tok)
		v, perr := strconv.ParseInt(strings.TrimPrefix(string(raw), "offset:"), 10, 32)
		if err != nil || perr != nil || !strings.HasPrefix(string(raw), "offset:") || v < 0 || int(v) > n {
			e := pcbenErrorf(http.StatusBadRequest, "ValidationException", "the nextToken is not valid")
			e.extra = map[string]any{"reason": "INVALID_PAGINATION_TOKEN"}
			return 0, 0, "", e
		}
		start = int(v)
	}
	end := min(start+pcbenInt(in, "maxResults", def), n)
	next := ""
	if end < n {
		next = base64.StdEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end)))
	}
	return start, end, next, nil
}

func mpdiscLocale(in map[string]any) string {
	if l := pcbenStr(in, "locale"); l != "" {
		return l
	}
	return "en-US"
}
