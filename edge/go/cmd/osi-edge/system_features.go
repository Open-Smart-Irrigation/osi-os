package main

import (
	"net/http"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

const systemFeaturesPath = "/api/system/features"

func init() {
	registerWithCatch(http.MethodGet, systemFeaturesPath, (*backend).getSystemFeatures, historyRouterCatch)
}

func (b *backend) getSystemFeatures(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	if r.Method == http.MethodGet && requestTargetPath(r) == systemFeaturesPath {
		// The History API Router answers before opening SQLite or verifying a bearer.
		respond(w, http.StatusOK,
			jsvalue.Property("generatedAt", jsvalue.Str(timestamp())),
			jsvalue.Property("features", jsvalue.Obj(
				jsvalue.Property("historyUxEnabled", jsvalue.Bool(true)),
				jsvalue.Property("historyComparisonEnabled", jsvalue.Bool(false)),
				jsvalue.Property("historyWorkspacesEnabled", jsvalue.Bool(false)),
				jsvalue.Property("historyAdvancedOverlaysEnabled", jsvalue.Bool(false)),
				jsvalue.Property("historyCloudAiEnabled", jsvalue.Bool(false)),
				jsvalue.Property("fieldJournalUxEnabled", jsvalue.Bool(false)),
				jsvalue.Property("scoped_access", jsvalue.Bool(scopedAccess())),
			)),
		)
		return
	}

	// Express also sends HEAD, case variants and trailing slashes to the
	// History API Router. Those requests proceed through its auth path.
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		historyAuthFailure(w, failure)
		return
	}
	if scopedAccess() {
		if problem := b.historyAccountProblem(r.Context(), session); problem != nil {
			historyError(w, problem.status, problem.text)
			return
		}
	}
	// On the migrated schema the router falls through to 404. Reproducing
	// first-request DDL, season backfill and schema-guard failures on this
	// path requires the shared History Router schema bootstrap.
	historyError(w, http.StatusNotFound, "History endpoint not found")
}
