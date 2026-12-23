package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The OPTIONS http-in nodes of the pinned flows.json (f7466016) have no Go
// registration. Those for one path under /api/ (account-link, reference-tree,
// environment-summary) are listed with /api/*. Node-RED 3.1.15, the version
// the image ships, registers only get, post, put, patch and delete
// (21-httpin.js), and settings.js sets no httpNodeCors, so none of them runs:
// their 204 and Access-Control headers never reach a client. Express answers
// instead, with 200 and the path's methods in Allow and in the body, or with
// its 404 page.
//
// Every allow below was recorded from Node-RED 3.1.15 with all enabled
// http-in nodes of the pinned flows in flow order; it was the same with and
// without Origin and Access-Control-Request-* headers.
type corsRoute struct{ path, allow string }

var corsOptionsPatterns = []struct {
	node, pattern string
	routes        []corsRoute
}{
	{"device-options-http", "/api/*", []corsRoute{
		{path: "/api/devices", allow: "GET,HEAD,POST"},
		{path: "/api/catalog", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001", allow: "DELETE"},
		{path: "/api/irrigation-zones/1", allow: "DELETE"},
		{path: "/api/irrigation-zones/1/devices/A840410000000001", allow: "PUT,DELETE"},
		{path: "/api/irrigation-zones/1/schedule", allow: "PUT"},
		{path: "/api/irrigation-zones/schedules/disable-all", allow: "POST"},
		{path: "/api/valve/A840410000000001", allow: "POST"},
		{path: "/api/devices/A840410000000001/dendro-history", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/dendro", allow: "PUT"},
		{path: "/api/devices/A840410000000001/temp", allow: "PUT"},
		{path: "/api/devices/A840410000000001/sensor-history", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/rain-history", allow: "GET,HEAD"},
		{path: "/api/account-link/status", allow: "GET,HEAD"},
		{path: "/api/irrigation-zones/1/timezone", allow: "PUT"},
		{path: "/api/sync/state", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/lsn50/mode", allow: "PUT"},
		{path: "/api/devices/A840410000000001/lsn50/interval", allow: "PUT"},
		{path: "/api/devices/A840410000000001/kiwi/interval", allow: "PUT"},
		{path: "/api/devices/A840410000000001/kiwi/temperature-humidity/enable", allow: "POST"},
		{path: "/api/devices/A840410000000001/strega/interval", allow: "PUT"},
		{path: "/api/devices/A840410000000001/lsn50/interrupt-mode", allow: "PUT"},
		{path: "/api/devices/A840410000000001/lsn50/5v-warmup", allow: "PUT"},
		{path: "/api/devices/A840410000000001/strega/model", allow: "PUT"},
		{path: "/api/devices/A840410000000001/strega/timed-action", allow: "PUT"},
		{path: "/api/devices/A840410000000001/strega/magnet", allow: "PUT"},
		{path: "/api/devices/A840410000000001/strega/partial-opening", allow: "PUT"},
		{path: "/api/devices/A840410000000001/strega/flushing", allow: "PUT"},
		{path: "/api/gateway/location", allow: "GET,HEAD,PUT"},
		{path: "/api/gateways/A840410000000001/location", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/rain-gauge", allow: "PUT"},
		{path: "/api/devices/A840410000000001/flow-meter", allow: "PUT"},
		{path: "/api/devices/A840410000000001/zone-assignments", allow: "GET,HEAD,PUT"},
		{path: "/api/devices/A840410000000001/soil-moisture-depths", allow: "PUT"},
		{path: "/api/devices/A840410000000001/chameleon", allow: "PUT"},
		{path: "/api/devices/A840410000000001/dendro-config", allow: "PUT"},
		{path: "/api/devices/A840410000000001/dendro-baseline/reset", allow: "POST"},
		{path: "/api/v1/valves/A840410000000001/cancel", allow: "POST"},
		{path: "/api/valve/A840410000000001/cancel", allow: "POST"},
		{path: "/api/devices/A840410000000001/chameleon/depth", allow: "PUT"},
		{path: "/api/devices/A840410000000001/watermark/calibration", allow: "GET,HEAD,PUT,DELETE"},
		{path: "/api/irrigation/recent-actuations", allow: "GET,HEAD"},
		{path: "/api/irrigation-zones/1/calibration", allow: "POST"},
		{path: "/api/irrigation-zones/1/rain-source", allow: "GET,HEAD,PUT"},
		{path: "/api/history/zones/1/cards", allow: "GET,HEAD"},
		{path: "/api/history/zones/1/cards/1/data", allow: "GET,HEAD"},
		{path: "/api/history/gateways/A840410000000001/cards", allow: "GET,HEAD"},
		{path: "/api/history/gateways/A840410000000001/cards/1/data", allow: "GET,HEAD"},
		{path: "/api/history/zones/1/cards/1/preferences", allow: "PUT"},
		{path: "/api/history/zones/1/cards/1/opened", allow: "POST"},
		{path: "/api/history/gateways/A840410000000001/cards/1/preferences", allow: "PUT"},
		{path: "/api/history/gateways/A840410000000001/cards/1/opened", allow: "POST"},
		{path: "/api/history/rollups/run", allow: "POST"},
		{path: "/api/history/zones/1/export.csv", allow: "GET,HEAD"},
		{path: "/api/history/export.csv", allow: "GET,HEAD"},
		{path: "/api/analysis/channels", allow: "GET,HEAD"},
		{path: "/api/analysis/series", allow: "POST"},
		{path: "/api/journal/catalog", allow: "GET,HEAD"},
		{path: "/api/journal/entries", allow: "GET,HEAD,POST"},
		{path: "/api/journal/entries/1", allow: "PUT"},
		{path: "/api/journal/entries/1/void", allow: "POST"},
		{path: "/api/journal/custom-vocab", allow: "POST"},
		{path: "/api/journal/custom-vocab/1", allow: "PUT"},
		{path: "/api/journal/plots", allow: "GET,HEAD,POST"},
		{path: "/api/journal/plots/1", allow: "PUT"},
		{path: "/api/journal/plot-groups", allow: "GET,HEAD,POST"},
		{path: "/api/journal/plot-groups/1", allow: "PUT"},
		{path: "/api/journal/export.csv", allow: "GET,HEAD"},
		{path: "/api/journal/export.package", allow: "GET,HEAD"},
		{path: "/api/journal/export.json", allow: "GET,HEAD"},
		{path: "/api/journal/export.adapt.json", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/sdi12/recipe/rollback", allow: "POST"},
		{path: "/api/devices/A840410000000001/sdi12/recipe/apply", allow: "POST"},
		{path: "/api/devices/A840410000000001/sdi12/config", allow: "PUT"},
		{path: "/api/sdi12/probe-profiles", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/sdi12/identify", allow: "POST"},
		{path: "/api/valves", allow: "GET,HEAD"},
		{path: "/api/valves/A840410000000001/schedules", allow: "GET,HEAD,POST"},
		{path: "/api/valves/A840410000000001/schedules/1", allow: "PUT,DELETE"},
		{path: "/api/valves/A840410000000001/plan/resend", allow: "POST"},
		{path: "/api/valves/A840410000000001/scheduler-status", allow: "POST"},
		{path: "/api/valves/A840410000000001/settings", allow: "PUT"},
		{path: "/api/me", allow: "GET,HEAD"},
		{path: "/api/users", allow: "GET,HEAD,POST"},
		{path: "/api/users/1/password-reset", allow: "POST"},
		{path: "/api/users/1/role", allow: "PUT"},
		{path: "/api/users/1/disabled", allow: "PUT"},
		{path: "/api/grants/zone", allow: "POST"},
		{path: "/api/grants/zone/1", allow: "DELETE"},
		{path: "/api/grants/plot", allow: "POST"},
		{path: "/api/grants/plot/1", allow: "DELETE"},
		{path: "/api/network/observations", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/installation-location", allow: "GET,HEAD,PUT"},
		{path: "/api/devices/A840410000000001/installation-location/revisions", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/radio-configuration/revisions", allow: "GET,HEAD"},
		{path: "/api/irrigation-zones/1/name", allow: "PUT"},
		{path: "/api/devices/A840410000000001/name", allow: "PUT"},
		{path: "/api/sync/outbox/recover", allow: "POST"},
		{path: "/api/irrigation-zones/1/irrigation-policy", allow: "GET,HEAD,PUT"},
		{path: "/api/irrigation-zones/1/irrigation-policy/pause", allow: "POST"},
		{path: "/api/irrigation-zones/1/irrigation-policy/retry-valve", allow: "POST"},
		{path: "/api/irrigation-zones/1/irrigation-policy/decisions", allow: "GET,HEAD"},
		{path: "/api/irrigation-zones", allow: "POST,GET,HEAD"},
		{path: "/api/account-link", allow: "POST,DELETE"},
		{path: "/api/devices/A840410000000001/reference-tree", allow: "PUT"},
		{path: "/api/sync/force", allow: "POST"},
		{path: "/api/irrigation-zones/1/environment-summary", allow: "GET,HEAD"},
		{path: "/api/v1/devices/A840410000000001/today-liters", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/chameleon/refresh-calibration", allow: "POST"},
		{path: "/api/improvement-requests", allow: "GET,HEAD,POST"},
		{path: "/api/improvement-requests/diagnostics-preview", allow: "GET,HEAD"},
		{path: "/api/devices/A840410000000001/radio-configuration", allow: "GET,HEAD,PUT"},
	}},
	{"auth-options-http", "/auth/*", []corsRoute{
		{path: "/auth/register", allow: "POST"},
		{path: "/auth/login", allow: "POST"},
	}},
	{"sys-cors-in", "/api/system/*", []corsRoute{
		{path: "/api/system/stats", allow: "GET,HEAD"},
		{path: "/api/system/reboot", allow: "POST"},
		{path: "/api/system/fan", allow: "POST"},
		{path: "/api/system/features", allow: "GET,HEAD"},
		{path: "/api/system/settings", allow: "GET,HEAD,PUT"},
	}},
	{"dendro-cors-http", "/api/dendrometer/*", []corsRoute{
		{path: "/api/dendrometer/A840410000000001/daily", allow: "GET,HEAD"},
		{path: "/api/dendrometer/A840410000000001/readings", allow: "GET,HEAD"},
	}},
	{"dendro-zone-cors-http", "/api/irrigation-zones/:zone_id/recommendations", []corsRoute{
		{path: "/api/irrigation-zones/1/recommendations", allow: "GET,HEAD"},
	}},
	{"dendro-location-cors-http", "/api/irrigation-zones/:zone_id/location", []corsRoute{
		{path: "/api/irrigation-zones/1/location", allow: "PUT"},
	}},
	{"zone-config-cors-http", "/api/irrigation-zones/:zone_id/config", []corsRoute{
		{path: "/api/irrigation-zones/1/config", allow: "PUT"},
	}},
}

// corsOptionsBackend has the gates a gateway has open: wireStockRoutes, and
// the adapters wireCloud builds. OPTIONS reaches none of their operations.
func corsOptionsBackend() *backend {
	b := &backend{}
	wireStockRoutes(b)
	b.accountChanges, b.forceSync, b.chameleonRefresh = &accountChanges{}, &forceAdapter{}, &chameleonRefreshAdapter{}
	return b
}

func corsOptionsCall(b *backend, path string, preflight bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodOptions, path, nil)
	if preflight {
		r.Header.Set("Origin", "http://example.invalid")
		r.Header.Set("Access-Control-Request-Method", "PUT")
		r.Header.Set("Access-Control-Request-Headers", "authorization")
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}

func corsAccessControl(h http.Header) []string {
	var names []string
	for name := range h {
		if strings.HasPrefix(name, "Access-Control-") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// wantAllow checks Express's automatic OPTIONS answer.
func wantAllow(t *testing.T, w *httptest.ResponseRecorder, allow string) {
	t.Helper()
	h := w.Header()
	if w.Code != http.StatusOK || h.Get("Allow") != allow || w.Body.String() != allow ||
		h.Get("Content-Type") != "text/html; charset=utf-8" || len(corsAccessControl(h)) != 0 {
		t.Errorf("OPTIONS = %d %v %q, want 200 with Allow and body %q and no Access-Control header",
			w.Code, h, w.Body.String(), allow)
	}
}

func TestCORSOptionsParity(t *testing.T) {
	b := corsOptionsBackend()
	paths := 0
	for _, p := range corsOptionsPatterns {
		for _, route := range p.routes {
			paths++
			t.Run(p.node+route.path, func(t *testing.T) {
				for _, preflight := range []bool{false, true} {
					wantAllow(t, corsOptionsCall(b, route.path, preflight), route.allow)
				}
			})
		}
	}
	if paths != 124 {
		t.Errorf("%d paths, want the 124 recorded paths", paths)
	}
}

// No handler of ours answers OPTIONS: a registration would hide the automatic answer.
func TestCORSOptionsNotRegistered(t *testing.T) {
	for _, table := range [][]route{routes, watermarkWriteRoutes, supportReadRoutes, supportFileRoutes, rawCSVRoutes,
		todayLitersRoutes, chameleonRefreshRoutes, accountChangeRoutes, forceRoutes, recoveryRoutes} {
		for _, rt := range table {
			if rt.method == http.MethodOptions {
				t.Errorf("OPTIONS /%s is registered", strings.Join(rt.segments, "/"))
			}
		}
	}
}

// The wildcards answer nothing either: a path without another method gets
// Express's 404 page, and matching stays case-insensitive with an optional
// trailing slash.
func TestCORSOptionsUnmatchedPaths(t *testing.T) {
	b := corsOptionsBackend()
	for _, path := range []string{
		"/auth", "/auth/", "/auth/no-such", "/auth/a/b",
		"/api", "/api/", "/api/no-such",
		"/api/system/no-such",
		"/api/dendrometer/A840410000000001/no-such",
	} {
		w := corsOptionsCall(b, path, true)
		want := "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot OPTIONS " +
			path + "</pre>\n</body>\n</html>\n"
		h := w.Header()
		if w.Code != http.StatusNotFound || w.Body.String() != want || h.Get("Allow") != "" || len(corsAccessControl(h)) != 0 ||
			h.Get("Content-Type") != "text/html; charset=utf-8" ||
			h.Get("Content-Security-Policy") != "default-src 'none'" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s = %d %v %q", path, w.Code, h, w.Body.String())
		}
	}
	for _, path := range []string{"/API/Devices", "/api/devices/", "/api/devices?x=1"} {
		if w := corsOptionsCall(b, path, true); w.Code != http.StatusOK || w.Header().Get("Allow") != "GET,HEAD,POST" {
			t.Errorf("%s = %d %q", path, w.Code, w.Header().Get("Allow"))
		}
	}
}
