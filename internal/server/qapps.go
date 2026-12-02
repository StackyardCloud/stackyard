package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/stackyard/stackyard/internal/awsmodels"
)

// Amazon Q Apps: REST JSON, signed "qapps" (data.qapps.* hosts). Every call
// names a Q Business application in the instance-id header; it must exist in
// Stackyard's Q Business store, and all Q Apps state is kept per instance.
// Only qapps-signed requests are claimed, so Q Business keeps its traffic.

const (
	qappAccount = "123456789012"
	qappRegion  = "us-east-1"
	qappUser    = "stackyard-user"
)

var qappsAPI = &wsdmAPI{
	signing:  "qapps",
	ops:      qappOperations,
	model:    awsmodels.QAppsModel,
	handlers: qappHandlers,
	fail:     respondQappError,
}

var qappHandlers = map[string]wsdmHandler{
	"AssociateLibraryItemReview":    (*Server).qappRateItem,
	"AssociateQAppWithUser":         (*Server).qappInstall,
	"BatchCreateCategory":           (*Server).qappCreateCategories,
	"BatchDeleteCategory":           (*Server).qappDeleteCategories,
	"BatchUpdateCategory":           (*Server).qappUpdateCategories,
	"CreateLibraryItem":             (*Server).qappCreateItem,
	"CreatePresignedUrl":            (*Server).qappCreatePresignedURL,
	"CreateQApp":                    (*Server).qappCreateApp,
	"DeleteLibraryItem":             (*Server).qappDeleteItem,
	"DeleteQApp":                    (*Server).qappDeleteApp,
	"DescribeQAppPermissions":       (*Server).qappDescribePermissions,
	"DisassociateLibraryItemReview": (*Server).qappUnrateItem,
	"DisassociateQAppFromUser":      (*Server).qappUninstall,
	"ExportQAppSessionData":         (*Server).qappExportSession,
	"GetLibraryItem":                (*Server).qappGetItem,
	"GetQApp":                       (*Server).qappGetApp,
	"GetQAppSession":                (*Server).qappGetSession,
	"GetQAppSessionMetadata":        (*Server).qappGetSessionMetadata,
	"ImportDocument":                (*Server).qappImportDocument,
	"ListCategories":                (*Server).qappListCategories,
	"ListLibraryItems":              (*Server).qappListItems,
	"ListQAppSessionData":           (*Server).qappListSessionData,
	"ListQApps":                     (*Server).qappListApps,
	"ListTagsForResource":           (*Server).qappListTags,
	"PredictQApp":                   (*Server).qappPredict,
	"StartQAppSession":              (*Server).qappStartSession,
	"StopQAppSession":               (*Server).qappStopSession,
	"TagResource":                   (*Server).qappTagResource,
	"UntagResource":                 (*Server).qappUntagResource,
	"UpdateLibraryItem":             (*Server).qappUpdateItem,
	"UpdateLibraryItemMetadata":     (*Server).qappUpdateItemMetadata,
	"UpdateQApp":                    (*Server).qappUpdateApp,
	"UpdateQAppPermissions":         (*Server).qappUpdatePermissions,
	"UpdateQAppSession":             (*Server).qappUpdateSession,
	"UpdateQAppSessionMetadata":     (*Server).qappUpdateSessionMetadata,
}

func (s *Server) handleQAppsRESTRouter(w http.ResponseWriter, r *http.Request) bool {
	if !wsdmSignedFor(r, "qapps", "data.qapps.", "qapps.") {
		return false
	}
	op, params := wsdmMatch(qappOperations, r.Method, rawRequestPath(r))
	if op == nil {
		respondQappError(w, &wsdmErr{status: http.StatusNotFound, code: "UnknownOperationException", msg: "unknown operation " + r.Method + " " + r.URL.Path})
		return true
	}
	s.wsdmServe(w, r, qappsAPI, op, params)
	return true
}

func respondQappError(w http.ResponseWriter, e *wsdmErr) {
	payload := map[string]string{"message": e.msg}
	switch e.code {
	case "ResourceNotFoundException", "ConflictException", "ContentTooLargeException":
		payload["resourceId"], payload["resourceType"] = e.resID, e.resType
	case "ServiceQuotaExceededException":
		payload["resourceId"], payload["resourceType"] = e.resID, e.resType
		payload["serviceCode"], payload["quotaCode"] = "qapps", "L-QAPPS"
	}
	body, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", e.code)
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

func qappNotFound(resType, id string) *wsdmErr {
	return &wsdmErr{status: http.StatusNotFound, code: "ResourceNotFoundException", msg: resType + " " + id + " not found", resID: id, resType: resType}
}

func qappConflict(resType, id, format string, args ...any) *wsdmErr {
	return &wsdmErr{status: http.StatusConflict, code: "ConflictException", msg: fmt.Sprintf(format, args...), resID: id, resType: resType}
}

func qappQuota(resType, format string, args ...any) *wsdmErr {
	return &wsdmErr{status: http.StatusPaymentRequired, code: "ServiceQuotaExceededException", msg: fmt.Sprintf(format, args...), resType: resType}
}

func qappISO(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func qappAppArn(instance, app string) string {
	return "arn:aws:qapps:" + qappRegion + ":" + qappAccount + ":application/" + instance + "/qapp/" + app
}

func qappSessionArn(instance, app, session string) string {
	return qappAppArn(instance, app) + "/session/" + session
}

// qappCleanTitle drops characters a Q App title can't hold and bounds it.
func qappCleanTitle(v string) string {
	v = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`{}\"<>`, r) {
			return -1
		}
		return r
	}, v)
	if rs := []rune(strings.TrimSpace(v)); len(rs) > 100 {
		v = string(rs[:100])
	}
	return strings.TrimSpace(v)
}
