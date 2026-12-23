package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf16"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

func init() {
	for _, path := range []string{"/api/journal/entries", "/api/journal/custom-vocab", "/api/journal/plots", "/api/journal/plot-groups"} {
		registerWithCatch("POST", path, (*backend).journalWriteHTTP, journalReadCatch)
		registerWithCatch("PUT", path+"/:uuid", (*backend).journalWriteHTTP, journalReadCatch)
	}
	registerWithCatch("POST", "/api/journal/entries/:uuid/void", (*backend).journalWriteHTTP, journalReadCatch)
}

func (b *backend) journalWriteHTTP(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
	b.serveJournalWrite(w, r, p, body, false)
}

// admitJournal is handleHttpRequest's order: bearer and secret, release gate, account. Only tests pass userSurface true.
func (b *backend) admitJournal(w http.ResponseWriter, r *http.Request, userSurface bool) (principal journalReadPrincipal, ok bool) {
	id, name, problem := journalBearer(r.Header.Get("Authorization"))
	if problem != nil {
		sendJournalProblem(w, *problem)
		return
	}
	if !userSurface {
		sendJournalJSON(w, 404, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str("journal_module_disabled")), jsvalue.Property("message", jsvalue.Str("The field journal is not available in this release"))))
		return
	}
	principal, problem = b.journalAccount(r.Context(), id, name)
	if problem != nil {
		sendJournalProblem(w, *problem)
		return
	}
	return principal, true
}

func (b *backend) serveJournalWrite(w http.ResponseWriter, r *http.Request, p params, body httpbody.Body, userSurface bool) {
	principal, ok := b.admitJournal(w, r, userSurface)
	if !ok {
		return
	}
	ctx := r.Context()
	var result jsvalue.Value
	var status int
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		j := journalWrite{ctx: ctx, tx: tx, p: principal, scoped: scopedAccess()}
		if err := j.checkRole(); err != nil {
			return err
		}
		if err := jwCheckBody(body.Value, r.ContentLength); err != nil {
			return err
		}
		var err error
		status, result, err = j.dispatch(r.Method, requestTargetPath(r), p["uuid"], body.Value)
		return err
	})
	if err != nil {
		sendJournalWriteFailure(w, err)
		return
	}
	b.invalidateScope(storedOf(principal.actor))
	sendJournalJSON(w, status, result)
}

type journalWrite struct {
	ctx    context.Context
	tx     *farmConn
	p      journalReadPrincipal
	scoped bool
}

func (j journalWrite) dispatch(method, path, id string, input jsvalue.Value) (int, jsvalue.Value, error) {
	status := http.StatusOK
	if method == "POST" && id == "" {
		status = http.StatusCreated
	}
	var v jsvalue.Value
	var err error
	if method == "POST" && id != "" && strings.HasPrefix(path, "/api/journal/entries/") && strings.HasSuffix(path, "/void") {
		v, err = j.voidEntry(input, id)
		return status, v, err
	}
	if method == "PUT" {
		if i := strings.LastIndexByte(path, '/'); i >= 0 && i < len(path)-1 {
			path = path[:i]
		}
	}
	switch path {
	case "/api/journal/entries":
		v, err = j.saveEntry(input, id)
	case "/api/journal/plots":
		v, err = j.savePlot(input, id, id == "")
	case "/api/journal/plot-groups":
		v, err = j.savePlotGroup(input, id)
	case "/api/journal/custom-vocab":
		v, err = j.saveVocab(input, id)
	default:
		err = jwError(404, "not_found", "Journal endpoint was not found")
	}
	return status, v, err
}

type journalWriteError struct {
	problem journalReadProblem
	details jsvalue.Value
}

func (e *journalWriteError) Error() string { return e.problem.message }
func jwError(status int, code, message string, details ...jsvalue.Value) error {
	e := &journalWriteError{journalReadProblem{status, code, message}, jsvalue.Nil()}
	if len(details) > 0 && details[0].Kind != jsvalue.Undefined {
		e.details = details[0]
	}
	return e
}
func sendJournalWriteFailure(w http.ResponseWriter, err error) {
	var failure *journalWriteError
	var problem *journalReadProblem
	switch {
	case errors.As(err, &failure) && failure.problem.status != 500:
		p := failure.problem
		sendJournalJSON(w, p.status, jsvalue.Obj(jsvalue.Property("error", jsvalue.Str(p.code)), jsvalue.Property("message", jsvalue.Str(p.message)), jsvalue.Property("details", failure.details)))
	case errors.As(err, &problem):
		sendJournalProblem(w, *problem)
	default:
		sendJournalProblem(w, journalReadError)
	}
}

func jwCheckBody(input jsvalue.Value, size int64) error {
	const maxBody = 256 * 1024
	encoded, err := jsvalue.Stringify(input)
	if size > maxBody || len(encoded) > maxBody {
		return jwError(413, "body_too_large", "Request body exceeds 256 KiB")
	}
	if err != nil || input.Kind == jsvalue.Undefined {
		return jwError(400, "invalid_json", "Request body must be JSON-serializable")
	}
	if input.Kind != jsvalue.Object {
		return jwError(400, "invalid_body", "Request body must be a JSON object")
	}
	for _, field := range input.Fields {
		key := string(utf16.Decode(field.Key))
		switch key {
		case "user_id", "principal", "origin", "gateway_device_eui", "gatewayDeviceEui", "author", "owner":
		default:
			if !strings.HasPrefix(key, "author_") && !strings.HasPrefix(key, "owner_") {
				continue
			}
		}
		return jwError(400, "identity_field_forbidden", "Request identity fields are server-derived", jsvalue.Obj(jsvalue.Property("field", jsvalue.Str(key))))
	}
	return nil
}

func jwUUID(v jsvalue.Value, field string, required bool) (string, error) {
	if !required && journalFilterEmpty(v) {
		return "", nil
	}
	if v.Kind == jsvalue.String {
		if id, ok := canonicalJournalUUID(v.MustString()); ok {
			return id, nil
		}
	}
	return "", jwError(400, "invalid_uuid", field+" must be a UUID")
}

func (j journalWrite) row(q string, args ...any) (jsvalue.Value, bool, error) {
	return networkWriteRow(j.ctx, j.tx, q, args...)
}
func (j journalWrite) rows(q string, args ...any) ([]jsvalue.Value, error) {
	rows, err := j.tx.QueryContext(j.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rowsToValues(rows)
}
func (j journalWrite) exec(q string, args ...any) error {
	_, err := j.tx.ExecContext(j.ctx, q, args...)
	return err
}
