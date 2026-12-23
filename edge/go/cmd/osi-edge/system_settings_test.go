package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSystemSettingsJournalUserSurfaceAlwaysFalse(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, scoped,
				`UPDATE users SET role='admin', updated_at='2026-01-01T00:00:00.000Z' WHERE id=1`,
				`INSERT INTO app_settings(key, value, updated_at) VALUES('journal_module_enabled', 'true', '2026-01-01T00:00:00.000Z')
				 ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			)
			token := historySessionToken(t, 1, "farmer")

			checkResponse := func(label string, w *httptest.ResponseRecorder) {
				t.Helper()
				if w.Code != http.StatusOK {
					t.Fatalf("%s: status = %d, body = %s", label, w.Code, w.Body.String())
				}
				raw := w.Body.String()
				var body map[string]any
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatalf("%s: decode JSON: %v (raw=%s)", label, err, raw)
				}
				if got, ok := body["journalModuleEnabled"].(bool); !ok || !got {
					t.Fatalf("%s: journalModuleEnabled = %#v, want true", label, body["journalModuleEnabled"])
				}
				if got, ok := body["journalUserSurface"].(bool); !ok || got {
					t.Fatalf("%s: journalUserSurface = %#v, want false", label, body["journalUserSurface"])
				}
				// api.js:278 and :357 place journalUserSurface directly after moduleDefaults.
				wantFragment := `},"journalUserSurface":false,`
				modIdx := strings.Index(raw, `"moduleDefaults":{`)
				fragIdx := strings.Index(raw, wantFragment)
				if modIdx < 0 || fragIdx < modIdx {
					t.Fatalf("%s: expected %q directly after moduleDefaults in %s", label, wantFragment, raw)
				}
			}

			getW := callPasswordStep(b, http.MethodGet, "/api/system/settings", token, "")
			checkResponse("GET", getW)

			putW := callPasswordStep(b, http.MethodPut, "/api/system/settings", token, `{"journalModuleEnabled":true,"journalUserSurface":true}`)
			checkResponse("PUT", putW)
		})
	}
}
