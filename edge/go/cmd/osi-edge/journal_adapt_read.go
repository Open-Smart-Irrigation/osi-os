package main

import (
	"net/http"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/journal/export.adapt.json", (*backend).getJournalADAPT, journalReadCatch)
}

func (b *backend) getJournalADAPT(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	if _, failure := b.journalPrincipal(r.Context(), r.Header.Get("Authorization")); failure != nil {
		sendJournalProblem(w, *failure)
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/journal/export.adapt.json" {
		sendJournalNotFound(w)
		return
	}
	sendJournalJSON(w, http.StatusNotImplemented, jsvalue.Obj(
		jsvalue.Property("error", jsvalue.Str("not_implemented")),
		jsvalue.Property("message", jsvalue.Str("ADAPT export is not available in Slice 1")),
	))
}
