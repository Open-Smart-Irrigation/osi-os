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
	b.serveJournalADAPT(w, r, false)
}

func (b *backend) serveJournalADAPT(w http.ResponseWriter, r *http.Request, userSurface bool) {
	if _, ok := b.admitJournal(w, r, userSurface); !ok {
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
