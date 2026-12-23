package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSystemFeaturesFlagsAndWireOrder(t *testing.T) {
	const prefix = `{"generatedAt":"`
	const body = `","features":{"historyUxEnabled":true,"historyComparisonEnabled":false,"historyWorkspacesEnabled":false,"historyAdvancedOverlaysEnabled":false,"historyCloudAiEnabled":false,"fieldJournalUxEnabled":false,"scoped_access":`
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	for _, tc := range []struct {
		name, env, target, auth, scoped string
	}{
		{"empty", "", systemFeaturesPath, "", "false"},
		{"off", "0", systemFeaturesPath, "", "false"},
		{"on", "1", systemFeaturesPath, "", "true"},
		{"padded", " 1 ", systemFeaturesPath, "", "false"},
		{"word", "true", systemFeaturesPath, "", "false"},
		{"query and invalid bearer", "1", systemFeaturesPath + "?scoped_access=0", "Bearer abc.def", "true"},
		{"unknown scoped account", "1", systemFeaturesPath, historySignedToken(`{"userId":424242,"username":"ghost"}`), "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", tc.env)
			// Direct GET must work without a database.
			w := historyRequest(&backend{}, http.MethodGet, tc.target, tc.auth)
			const layout = "2006-01-02T15:04:05.000Z"
			head, _, ok := strings.Cut(w.Body.String(), body)
			if !ok || !strings.HasPrefix(head, prefix) {
				t.Fatalf("missing generatedAt or ordered feature fields: %q", w.Body.String())
			}
			stamp := strings.TrimPrefix(head, prefix)
			if _, err := time.Parse(layout, stamp); err != nil {
				t.Fatalf("generatedAt: %v", err)
			}
			historyCheck(t, w, http.StatusOK, prefix+stamp+body+tc.scoped+"}}")
		})
	}
}

func TestSystemFeaturesSignInStepGate(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	w := historyRequest(&backend{}, http.MethodGet, systemFeaturesPath, issuePasswordStep(t, historyTestSecret, time.Now()))
	const want = `{"code":"password_change_required","message":"Set a new password to continue."}`
	if w.Code != http.StatusForbidden || w.Body.String() != want || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("response = %d %q %v", w.Code, w.Body.String(), w.Header())
	}
}

func TestSystemFeaturesHistoryRouterFallthrough(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "1")
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/API/system/features"},
		{http.MethodGet, systemFeaturesPath + "/"},
		{http.MethodHead, systemFeaturesPath},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			historyCheck(t, historyRequest(b, tc.method, tc.path, ""), http.StatusUnauthorized, `{"error":"Unauthorized"}`)
			unknown := historySignedToken(`{"iat":4102444800000,"userId":424242,"username":"ghost"}`)
			checkSignInRefusal(t, historyRequest(b, tc.method, tc.path, unknown))
			renamed := historySignedToken(`{"iat":4102444800000,"userId":1,"username":"ghost"}`)
			historyCheck(t, historyRequest(b, tc.method, tc.path, renamed), http.StatusForbidden, `{"error":"forbidden"}`)
			enabled := historySignedToken(`{"iat":4102444800000,"userId":1,"username":"farmer"}`)
			historyCheck(t, historyRequest(b, tc.method, tc.path, enabled), http.StatusNotFound, `{"error":"History endpoint not found"}`)
		})
	}
}
