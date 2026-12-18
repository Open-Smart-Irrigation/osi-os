package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// Release 1.0 withholds history workspaces, saved analysis views, the advanced
// history routes and UC512 outlet control. The patterns are those of
// scripts/test-release-1.0-surfaces.js.
var releaseSurfaceWithheld = regexp.MustCompile(`(?i)/history/workspaces(/|$)|/history/.*/advanced(/|$)|/analysis/views(/|$)|uc512|/outlets?(/|$)`)

func TestReleaseSurfaceRouteCatalogExcludesWithheld(t *testing.T) {
	if len(routes) == 0 {
		t.Fatal("no routes are registered")
	}
	for _, rt := range routes {
		if pattern := "/" + strings.Join(rt.segments, "/"); releaseSurfaceWithheld.MatchString(pattern) {
			t.Errorf("withheld route is registered: %s %s", rt.method, pattern)
		}
	}
}

func TestReleaseSurfaceWithheldRoutesAnswer404(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "0")
	farmer := historySessionToken(t, 1, "farmer")
	for _, target := range []string{
		"/api/history/workspaces",
		"/api/history/workspaces/",
		"/api/history/workspaces?zoneId=1",
		"/api/HISTORY/Workspaces",
		"/api/history/workspaces/1",
		"/api/history/workspaces/1/",
		"/api/analysis/views",
		"/api/analysis/views/",
		"/api/analysis/views?ignored=1",
		"/api/ANALYSIS/Views",
		"/api/analysis/views/1",
		"/api/analysis/views/1/",
		"/api/history/zones/1/cards/z-1:soil:root-zone/advanced",
		"/api/history/zones/1/cards/z-1:soil:root-zone/advanced/",
		"/api/HISTORY/Zones/1/Cards/z-1:soil:root-zone/ADVANCED",
		"/api/history/gateways/0016C001F1000001/cards/gateway-hub/advanced",
		"/api/history/gateways/0016C001F1000001/cards/gateway-hub/advanced/",
		"/api/uc512/A840410000000001",
		"/api/devices/A840410000000001/uc512",
		"/api/devices/A840410000000001/outlet",
		"/api/devices/A840410000000001/outlets",
		"/api/devices/A840410000000001/outlets/1",
		"/api/valve/A840410000000001/outlets/1",
		"/api/valves/A840410000000001/outlets/1/",
	} {
		path, _, _ := strings.Cut(target, "?")
		if !releaseSurfaceWithheld.MatchString(path) {
			t.Errorf("%s is outside the withheld patterns", target)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions} {
			for _, authorization := range []string{"", farmer} {
				// The router's own miss, not a handler's 404 body.
				w := historyRequest(b, method, target, authorization)
				if !routerMiss(w, method, target) {
					t.Errorf("%s %s (authorized=%t) = %d %q, want the router's 404",
						method, target, authorization != "", w.Code, w.Body.String())
				}
			}
		}
	}
}

func TestReleaseSurfaceActiveRoutesRemain(t *testing.T) {
	const zone = "/api/history/zones/1/cards"
	const gateway = "/api/history/gateways/0016C001F1000001/cards"
	for _, example := range []struct {
		method, path string
		handler      handlerFunc
	}{
		{http.MethodGet, zone, (*backend).listZoneHistoryCards},
		{http.MethodGet, zone + "/card/data", (*backend).readZoneHistoryCardData},
		{http.MethodPut, zone + "/card/preferences", (*backend).updateZoneHistoryCard},
		{http.MethodPost, zone + "/card/opened", (*backend).openZoneHistoryCard},
		{http.MethodGet, gateway, (*backend).listGatewayHistoryCards},
		{http.MethodGet, gateway + "/card/data", (*backend).readGatewayHistoryCardData},
		{http.MethodPut, gateway + "/card/preferences", (*backend).updateGatewayHistoryCard},
		{http.MethodPost, gateway + "/card/opened", (*backend).openGatewayHistoryCard},
		{http.MethodGet, "/api/analysis/channels", (*backend).readAnalysisChannels},
	} {
		rt, _, _, _ := lookup(example.method, example.path)
		if rt == nil {
			t.Errorf("%s %s is not registered", example.method, example.path)
			continue
		}
		if reflect.ValueOf(rt.handler).Pointer() != reflect.ValueOf(example.handler).Pointer() {
			t.Errorf("%s %s reaches another handler", example.method, example.path)
		}
		if strings.HasPrefix(example.path, "/api/history/") &&
			reflect.ValueOf(rt.catch).Pointer() != reflect.ValueOf(historyRouterCatch).Pointer() {
			t.Errorf("%s %s is not on the History router's catch", example.method, example.path)
		}
	}
}

// The History API Router answers every thrown error itself, as { error: message }.
func TestReleaseSurfaceHistoryRouterCatchEnvelope(t *testing.T) {
	w := httptest.NewRecorder()
	historyRouterCatch(w, &jsvalue.JSError{Name: "TypeError", Message: "Cannot read properties of undefined (reading 'x')"})
	historyCheck(t, w, http.StatusInternalServerError, `{"error":"Cannot read properties of undefined (reading 'x')"}`)
}

// expressEscape is escape-html, which Express's final handler applies.
var expressEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")

// routerMiss reports the router's own 404: Express's final handler page
// "Cannot <method> <path>" (no body for HEAD), not a handler's 404.
func routerMiss(w *httptest.ResponseRecorder, method, target string) bool {
	path, _, _ := strings.Cut(target, "?")
	body := ""
	if method != http.MethodHead {
		body = "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot " +
			method + " " + expressEscape.Replace(path) + "</pre>\n</body>\n</html>\n"
	}
	return w.Code == http.StatusNotFound && w.Header().Get("Content-Type") == "text/html; charset=utf-8" && w.Body.String() == body
}
