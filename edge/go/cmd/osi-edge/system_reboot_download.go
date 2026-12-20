package main

import (
	"net/http"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

// POST /api/system/reboot (sys-reboot-fn) and GET /download/database (its
// Admin Read Guard, then Set Download Headers).
func init() {
	register("POST", "/api/system/reboot", (*backend).postSystemReboot)
	register("GET", "/download/database", (*backend).downloadDatabase)
}

// postSystemReboot schedules the delayed reboot through the one guarded
// executor (scheduleReboot, reboot.go) and answers as 0.9 does. 0.9 answers
// before its reboot runs, so the answer is the same where no executor exists:
// under Go tests, the harness, an alternate data root and off OpenWrt.
func (b *backend) postSystemReboot(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, ok := b.systemAdminSession(w, r)
	if !ok {
		return
	}
	b.scheduleReboot()
	p := jsvalue.Property
	settingsRespond(w, 200, p("status", jsvalue.Str("rebooting")),
		p("message", jsvalue.Str("System will reboot in 3 seconds")), p("requested_by", session.Username))
}

// downloadDatabase never sends the database (AGENTS.md Security): with
// scoped access the admin guard answers first, then the route refuses.
func (b *backend) downloadDatabase(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	if scopedAccess() {
		if status, text := b.adminReadRefusal(r.Context(), r.Header.Get("Authorization"), eventTraceNow()); status != 0 {
			sendJSON(w, status, jsvalue.Obj(jsvalue.Property("message", jsvalue.Str(text))))
			return
		}
	}
	sendJSON(w, 403, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str("Database download is disabled"))))
}
