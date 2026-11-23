package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

type backend struct {
	db        *sql.DB
	testHooks bool
	writes    sync.RWMutex
	secrets   sync.Mutex
	scopes    sync.Map
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if problem := recover(); problem != nil {
			log.Printf("HTTP handler panic (%T)", problem)
			sendText(w, 500, "text/plain", "Internal Server Error")
		}
	}()
	if b.testHooks {
		if r.Method == "GET" && r.URL.Path == "/__test/ready" {
			sendJSON(w, 200, jsvalue.Obj(jsvalue.Property("ok", jsvalue.Bool(true))))
			return
		}
		if r.Method == "POST" && r.URL.Path == "/__test/settle" {
			b.writes.Lock()
			b.writes.Unlock()
			sendJSON(w, 200, jsvalue.Obj(jsvalue.Property("ok", jsvalue.Bool(true))))
			return
		}
	}

	path := strings.ToLower(strings.TrimSuffix(r.URL.Path, "/"))
	allow := allowedMethods(path)
	if allow != "" && r.Method == "OPTIONS" {
		w.Header().Set("Allow", allow)
		sendText(w, 200, "text/html", allow)
		return
	}
	authRoute := r.Method == "POST" && (path == "/auth/login" || path == "/auth/register")
	meRoute := (r.Method == "GET" || r.Method == "HEAD") && path == "/api/me"
	if !authRoute && !meRoute {
		http.NotFound(w, r)
		return
	}

	header := r.Header.Get("Authorization")
	stepRoute := r.Method + " " + strings.TrimRight(r.URL.Path, "/")
	if stepRoute != "GET /api/me" && stepRoute != "POST /auth/login" && mustChangePassword(header) {
		sendJSON(w, 403, jsvalue.Obj(
			jsvalue.Property("code", jsvalue.Str("password_change_required")),
			jsvalue.Property("message", jsvalue.Str("Set a new password to continue.")),
		))
		return
	}
	if meRoute {
		b.me(w, r)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()

	payload, err := parseBody(w, r)
	if err != nil {
		log.Printf("auth request body rejected")
		sendText(w, 500, "text/plain", "Internal Server Error")
		return
	}
	if path == "/auth/register" {
		b.register(w, r, payload)
	} else {
		b.login(w, r, payload)
	}
}

func allowedMethods(path string) string {
	switch path {
	case "/auth/register", "/auth/login":
		return "POST"
	case "/api/me":
		return "GET,HEAD"
	default:
		return ""
	}
}

func mustChangePassword(header string) bool {
	if !strings.HasPrefix(header, "Bearer ") {
		return false
	}
	part, _, _ := strings.Cut(jsvalue.Trim(header[7:]), ".")
	payload, err := auth.DecodeTokenPart(part)
	return err == nil && payload.Get("mustChangePassword").Bool
}

func parseBody(w http.ResponseWriter, r *http.Request) (jsvalue.Value, error) {
	const maxBody = 5 * 1024 * 1024
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil || len(body) == 0 {
		return jsvalue.Obj(), err
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
		value, err := jsvalue.Parse(body)
		if err == nil && value.Kind != jsvalue.Object && value.Kind != jsvalue.Array {
			return jsvalue.Value{}, fmt.Errorf("expected JSON object or array")
		}
		return value, err
	case "application/x-www-form-urlencoded":
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return jsvalue.Value{}, err
		}
		result := jsvalue.Obj()
		for _, key := range []string{"username", "password", "newPassword"} {
			parts := values[key]
			switch len(parts) {
			case 0:
			case 1:
				result.Set(jsvalue.Property(key, jsvalue.Str(parts[0])))
			default:
				items := make([]jsvalue.Value, len(parts))
				for i, part := range parts {
					items[i] = jsvalue.Str(part)
				}
				result.Set(jsvalue.Property(key, jsvalue.Arr(items...)))
			}
		}
		return result, nil
	default:
		return jsvalue.Obj(), nil
	}
}

func scopedAccess() bool { return os.Getenv("OSI_SCOPED_ACCESS") == "1" }

func sendText(w http.ResponseWriter, status int, mediaType, text string) {
	w.Header().Set("Content-Type", mediaType+"; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, text)
}

func sendJSON(w http.ResponseWriter, status int, value jsvalue.Value) {
	body, err := jsvalue.Stringify(value)
	if err != nil {
		panic(err)
	}
	sendText(w, status, "application/json", string(body))
}

func respond(w http.ResponseWriter, status int, fields ...jsvalue.Field) {
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	sendJSON(w, status, jsvalue.Obj(fields...))
}

func message(w http.ResponseWriter, status int, text string) {
	respond(w, status, jsvalue.Property("message", jsvalue.Str(text)))
}

func databaseError(w http.ResponseWriter, text string, err error) {
	respond(w, 500,
		jsvalue.Property("message", jsvalue.Str(text)),
		jsvalue.Property("detail", jsvalue.Str(err.Error())),
	)
}
