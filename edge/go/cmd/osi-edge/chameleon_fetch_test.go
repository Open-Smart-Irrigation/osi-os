package main

// calibration-missing-query and calibration-batch-fetch against a fake
// transport and a disposable copy of the seed database: no test here opens a
// connection. Every URL, token and password is synthetic, and every variable
// the fetch reads is set by the test.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	cfMissing = "99887766554433AA"
	cfServer  = "https://cloud.invalid"
	cfToken   = "synthetic-stored-token"
	cfTarget  = cfServer + "/api/v1/sync/chameleon/calibrations/lookup"
)

// cfEnv hides the host's values of the variables the fetch reads.
func cfEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"CLOUD_SERVER_URL", "CLOUD_SYNC_TOKEN", "SYNC_TOKEN", "OSI_CLOUD_REST_TIMEOUT_MS"} {
		t.Setenv(name, "")
	}
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-mqtt-password")
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "high")
}

// cfAccount sets the only account's mode, server URL and sync token, and links
// the gateway to that server.
func cfAccount(h *lsn50DendroHarness, mode string, server, token any) {
	h.t.Helper()
	cbInsert(h, "UPDATE users SET auth_mode=?, server_url=?, server_sync_token=? WHERE id=1", mode, server, token)
	cbInsert(h, `INSERT INTO sync_link_state(peer_node,linked,server_url,cloud_user_id,gateway_device_eui,updated_at)
		VALUES ('cloud',1,?,'42','0016C001F1000001','2026-01-01T00:00:00.000Z')
		ON CONFLICT(peer_node) DO UPDATE SET server_url=excluded.server_url, cloud_user_id=excluded.cloud_user_id`, server)
	h.exec(`INSERT OR IGNORE INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at)
		VALUES (1,'11111111-1111-4111-8111-111111111111','0016C001F1000001','2026-01-01','2026-01-01')`)
}

// cfFallback names a server and tokens in the environment that no lookup may use.
func cfFallback(t *testing.T) {
	t.Helper()
	t.Setenv("CLOUD_SERVER_URL", "https://env.invalid")
	t.Setenv("CLOUD_SYNC_TOKEN", "synthetic-cloud-token")
	t.Setenv("SYNC_TOKEN", "synthetic-sync-token")
}

// newCFHarness is a linked gateway whose only local calibration is cbArray's.
func newCFHarness(t *testing.T) *lsn50DendroHarness {
	t.Helper()
	cfEnv(t)
	h := newCPHarness(t)
	cfAccount(h, "server", cfServer, cfToken)
	return h
}

func cfClock() time.Time { return cpNow }

func cfAnswer(status int, body string) *zoneForecastFake {
	return &zoneForecastFake{answer: func(*http.Request) (int, string, error) { return status, body, nil }}
}

func cfFetch(h *lsn50DendroHarness, transport http.RoundTripper) {
	h.t.Helper()
	if err := h.b.fetchPeerCalibrations(h.t.Context(), transport, cfClock); err != nil {
		h.t.Fatal(err)
	}
}

// cfRequested is the sorted array ids of the only request, nil without one.
func cfRequested(t *testing.T, fake *zoneForecastFake) []string {
	t.Helper()
	if len(fake.requests) == 0 {
		return nil
	}
	if len(fake.requests) != 1 {
		t.Fatalf("%d requests", len(fake.requests))
	}
	body, err := jsvalue.Parse([]byte(fake.bodies[0]))
	if err != nil || len(body.Fields) != 1 || body.Get("array_ids").Kind != jsvalue.Array {
		t.Fatalf("request body %q", fake.bodies[0])
	}
	var ids []string
	for _, id := range body.Get("array_ids").List {
		if id.Kind != jsvalue.String {
			t.Fatalf("request body %q", fake.bodies[0])
		}
		ids = append(ids, id.MustString())
	}
	slices.Sort(ids)
	return ids
}

func TestChameleonFetchMissCutoff(t *testing.T) {
	// The clock is 2026-12-14T12:34:56.789Z.
	for _, c := range []struct {
		name, array, at string
		excluded        bool
	}{
		{"no miss", "", "", false},
		{"older than 24 hours", cfMissing, "2026-12-13T12:34:55.999Z", false},
		{"exactly 24 hours", cfMissing, "2026-12-13T12:34:56.000Z", false},
		{"newer by a fraction of the cutoff second", cfMissing, "2026-12-13T12:34:56.999Z", false},
		{"newer by a whole second", cfMissing, "2026-12-13T12:34:57.000Z", true},
		{"a future miss", cfMissing, "2027-01-01T00:00:00.000Z", true},
		{"a space separated time", cfMissing, "2026-12-13 12:34:57", true},
		{"an offset time", cfMissing, "2026-12-13T14:34:57+02:00", true},
		{"an unreadable time", cfMissing, "not a time", false},
		{"a miss stored in lower case", strings.ToLower(cfMissing), "2026-12-14T12:00:00.000Z", false},
		{"a miss of another array", cpThirdArray, "2026-12-14T12:00:00.000Z", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCFHarness(t)
			cpStatus(h, strings.ToLower(cfMissing), nil)
			if c.array != "" {
				h.exec(fmt.Sprintf(`INSERT INTO chameleon_calibration_misses(array_id, last_tried, reason)
					VALUES ('%s','%s','not_found')`, c.array, c.at))
			}
			fake := cfAnswer(200, `{}`)
			cfFetch(h, fake)
			want := []string{cfMissing}
			if c.excluded {
				want = nil
			}
			if got := cfRequested(t, fake); !slices.Equal(got, want) {
				t.Errorf("requested %v, want %v", got, want)
			}
		})
	}
}

func TestChameleonFetchSelection(t *testing.T) {
	t.Run("distinct upper case ids without a calibration", func(t *testing.T) {
		h := newCFHarness(t)
		for _, array := range []any{strings.ToLower(cfMissing), cfMissing, strings.ToLower(cbArray), cbArray,
			cpThirdArray, "not-an-id", nil} {
			cbInsert(h, "INSERT INTO chameleon_readings (deveui, recorded_at, array_id) VALUES (?, ?, ?)", lsn50EUI, cbAt, array)
		}
		fake := cfAnswer(200, `{}`)
		cfFetch(h, fake)
		// The flow sends what is stored; only the answer's ids are validated.
		if got, want := cfRequested(t, fake), []string{cfMissing, cpThirdArray, "NOT-AN-ID"}; !slices.Equal(got, want) {
			t.Fatalf("requested %v, want %v", got, want)
		}
		request := fake.requests[0]
		if request.Method != http.MethodPost || request.URL.String() != cfTarget {
			t.Errorf("%s %s", request.Method, request.URL)
		}
		want := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + cfToken}}
		if fmt.Sprint(request.Header) != fmt.Sprint(want) {
			t.Errorf("headers %v", request.Header)
		}
		if request.ContentLength != int64(len(fake.bodies[0])) {
			t.Errorf("content length %d for %q", request.ContentLength, fake.bodies[0])
		}
	})
	t.Run("the request body", func(t *testing.T) {
		h := newCFHarness(t)
		cpStatus(h, strings.ToLower(cfMissing), nil)
		fake := cfAnswer(200, `{}`)
		cfFetch(h, fake)
		if want := `{"array_ids":["` + cfMissing + `"]}`; len(fake.bodies) != 1 || fake.bodies[0] != want {
			t.Errorf("bodies %q", fake.bodies)
		}
	})
	t.Run("a calibration of the seed", func(t *testing.T) {
		cfEnv(t)
		h := newCBHarness(t)
		cfAccount(h, "server", cfServer, cfToken)
		cbInsert(h, `INSERT INTO chameleon_readings (deveui, recorded_at, array_id)
			SELECT ?, ?, lower(array_id) FROM chameleon_calibrations`, lsn50EUI, cbAt)
		h.rows(`SELECT COUNT(*) > 1 AS n FROM chameleon_readings`, `[{"n":1}]`)
		cpStatus(h, cfMissing, nil)
		fake := cfAnswer(200, `{}`)
		cfFetch(h, fake)
		if got := cfRequested(t, fake); !slices.Equal(got, []string{cfMissing}) {
			t.Errorf("requested %v", got)
		}
	})
}

func TestChameleonFetchNothingToDo(t *testing.T) {
	missing := func(h *lsn50DendroHarness) { cpStatus(h, cfMissing, nil) }
	for _, c := range []struct {
		name  string
		setup func(*lsn50DendroHarness)
	}{
		{"no diagnostic", func(*lsn50DendroHarness) {}},
		{"only calibrated arrays", func(h *lsn50DendroHarness) { cpStatus(h, cbArray, nil) }},
		{"no server url", func(h *lsn50DendroHarness) { missing(h); cfAccount(h, "server", nil, cfToken) }},
		{"no token", func(h *lsn50DendroHarness) { missing(h); cfAccount(h, "server", cfServer, "") }},
		{"a null token", func(h *lsn50DendroHarness) { missing(h); cfAccount(h, "server", cfServer, nil) }},
		{"a local account", func(h *lsn50DendroHarness) { missing(h); cfAccount(h, "local", cfServer, cfToken) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCFHarness(t)
			cfFallback(t)
			c.setup(h)
			before := cpEverything(h)
			fake := cfAnswer(200, `{"not_found":["`+cfMissing+`"]}`)
			cfFetch(h, fake)
			if len(fake.requests) != 0 {
				t.Errorf("%d requests", len(fake.requests))
			}
			if after := cpEverything(h); after != before {
				t.Errorf("the database changed:\n%s\n%s", before, after)
			}
		})
	}
	// A canceled context fails any query, so only no query passes.
	t.Run("no transport reads nothing", func(t *testing.T) {
		h := newCFHarness(t)
		missing(h)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := h.b.fetchCalibrations(ctx, nil, cfClock, &refreshTarget{}); err != nil {
			t.Fatal(err)
		}
		if err := h.b.fetchPeerCalibrations(ctx, cfAnswer(200, `{}`), cfClock); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected the canceled context to fail the query, got %v", err)
		}
	})
}

func TestChameleonFetchConfiguration(t *testing.T) {
	for _, c := range []struct{ name, server, target string }{
		{"stored values", cfServer, cfTarget},
		{"one trailing slash", cfServer + "/", cfTarget},
		{"a base path", cfServer + "/osi", cfServer + "/osi/api/v1/sync/chameleon/calibrations/lookup"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCFHarness(t)
			cpStatus(h, cfMissing, nil)
			cfAccount(h, "server", c.server, cfToken)
			cfFallback(t)
			fake := cfAnswer(200, `{}`)
			cfFetch(h, fake)
			if len(fake.requests) != 1 {
				t.Fatalf("%d requests", len(fake.requests))
			}
			if got := fake.requests[0].URL.String(); got != c.target {
				t.Errorf("URL %s, want %s", got, c.target)
			}
			if got := fake.requests[0].Header.Get("Authorization"); got != "Bearer "+cfToken {
				t.Errorf("authorization %q", got)
			}
		})
	}
}

func TestChameleonFetchTimeout(t *testing.T) {
	for _, c := range []struct {
		name, value string
		want        time.Duration
	}{
		{"unset", "", 30 * time.Second},
		{"configured", "5000", 5 * time.Second},
		{"a fraction", "1500.5", 1500500 * time.Microsecond},
		{"spaces", " 2000 ", 2 * time.Second},
		{"zero", "0", 30 * time.Second},
		{"not a number", "soon", 30 * time.Second},
		{"below the minimum", "10", time.Second},
		{"negative", "-5", time.Second},
		{"unbounded", "Infinity", math.MaxInt32 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("OSI_CLOUD_REST_TIMEOUT_MS", c.value)
			if got := chameleonLookupTimeout(); got != c.want {
				t.Errorf("%q = %s, want %s", c.value, got, c.want)
			}
		})
	}
	t.Run("the request carries the deadline", func(t *testing.T) {
		h := newCFHarness(t)
		cpStatus(h, cfMissing, nil)
		t.Setenv("OSI_CLOUD_REST_TIMEOUT_MS", "600000")
		var left time.Duration
		cfFetch(h, &zoneForecastFake{answer: func(request *http.Request) (int, string, error) {
			if at, ok := request.Context().Deadline(); ok {
				left = time.Until(at)
			}
			return 200, `{}`, nil
		}})
		if left <= 9*time.Minute || left > 10*time.Minute {
			t.Errorf("deadline in %s", left)
		}
	})
}

// cfRefused fails on an error that names a synthetic URL, token or password.
func cfRefused(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, secret := range []string{".invalid", "synthetic", "127.0.0.1", "S-TEST"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error names %q: %v", secret, err)
		}
	}
}

func TestChameleonFetchEndpointRules(t *testing.T) {
	for _, c := range []struct {
		name, server, password string
		want                   error
	}{
		{"unlinked", cfServer, "", errChameleonLookupUnlinked},
		{"a blank password", cfServer, "  ", errChameleonLookupUnlinked},
		{"plain http", "http://cloud.invalid", "synthetic-mqtt-password", errChameleonLookupEndpoint},
		{"plain http to a loopback look-alike", "http://127.0.0.1.invalid", "synthetic-mqtt-password", errChameleonLookupEndpoint},
		{"no host", "https://:443", "synthetic-mqtt-password", errChameleonLookupEndpoint},
		{"another protocol", "ftp://cloud.invalid", "synthetic-mqtt-password", errChameleonLookupRequest},
		{"no protocol", "cloud.invalid", "synthetic-mqtt-password", errChameleonLookupRequest},
		{"an unreadable url", "https://cloud .invalid", "synthetic-mqtt-password", errChameleonLookupRequest},
		{"loopback address", "http://127.0.0.1:1", "synthetic-mqtt-password", nil},
		{"loopback name", "http://localhost:1", "synthetic-mqtt-password", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newCFHarness(t)
			cpStatus(h, cfMissing, nil)
			cfAccount(h, "server", c.server, cfToken)
			// The request repeats the link check on a peer already read.
			peer, ok, err := calibrationPeer(t.Context(), h.b.db)
			if err != nil || !ok {
				t.Fatalf("no peer: %v", err)
			}
			t.Setenv("DEVICE_MQTT_PASSWORD", c.password)
			before := cpEverything(h)
			fake := cfAnswer(200, `{}`)
			err = h.b.fetchCalibrations(t.Context(), fake, cfClock, &peer)
			if c.want == nil {
				if err != nil || len(fake.requests) != 1 {
					t.Fatalf("%d requests, %v", len(fake.requests), err)
				}
				return
			}
			cfRefused(t, err)
			if !errors.Is(err, c.want) || len(fake.requests) != 0 {
				t.Errorf("%d requests, %v", len(fake.requests), err)
			}
			if after := cpEverything(h); after != before {
				t.Errorf("the database changed:\n%s\n%s", before, after)
			}
		})
	}
}

// cfAnswerBoth calibrates cbArray and reports cfMissing as not found.
func cfAnswerBoth() string {
	return `{"calibrations":[` + cpRow(strings.ToLower(cbArray), 2, "") + `],"not_found":["` + cfMissing + `"]}`
}

// newCFBackfillHarness has cbArray and cfMissing to ask for, cbArray with a
// linked and an unlinked row to fill.
func newCFBackfillHarness(t *testing.T) (h *lsn50DendroHarness, linked, unlinked int64) {
	t.Helper()
	h = newCFHarness(t)
	h.exec("DELETE FROM sync_link_state") // cpBackfillRows links the gateway itself
	linked, unlinked = cpBackfillRows(h)
	cfAccount(h, "server", cfServer, cfToken)
	cpStatus(h, cfMissing, nil)
	return h, linked, unlinked
}

type cfTransport func(*http.Request) (*http.Response, error)

func (f cfTransport) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestChameleonFetchFailure(t *testing.T) {
	status := func(code int) func(context.CancelFunc) http.RoundTripper {
		// The body would calibrate, so a status taken as success would write.
		return func(context.CancelFunc) http.RoundTripper { return cfAnswer(code, cfAnswerBoth()) }
	}
	body := func(r io.Reader) func(context.CancelFunc) http.RoundTripper {
		return func(context.CancelFunc) http.RoundTripper {
			return cfTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(r)}, nil
			})
		}
	}
	for _, c := range []struct {
		name, timeout string
		transport     func(context.CancelFunc) http.RoundTripper
		want          string
		cause         error
	}{
		{"status 199", "", status(199), "status=199 reason=http_error", nil},
		{"a redirect", "", status(301), "status=301 reason=http_error", nil},
		{"status 401", "", status(401), "status=401 reason=http_error", nil},
		{"status 404", "", status(404), "status=404 reason=http_error", nil},
		{"status 500", "", status(500), "status=500 reason=http_error", nil},
		{"a transport error", "", func(context.CancelFunc) http.RoundTripper {
			return &zoneForecastFake{answer: func(request *http.Request) (int, string, error) {
				return 0, "", fmt.Errorf("dial %s with %s", request.URL, request.Header.Get("Authorization"))
			}}
		}, "reason=request_failed", nil},
		{"a broken body", "", body(iotest.ErrReader(errors.New("synthetic read failure"))), "reason=request_failed", nil},
		{"a body cut off", "", body(io.MultiReader(strings.NewReader(cfAnswerBoth()),
			iotest.ErrReader(io.ErrUnexpectedEOF))), "reason=request_failed", nil},
		{"an oversized body", "", body(strings.NewReader(cfAnswerBoth() + strings.Repeat(" ", chameleonLookupMaxBody))),
			"reason=invalid_response", nil},
		{"canceled during the request", "", func(cancel context.CancelFunc) http.RoundTripper {
			return cfTransport(func(request *http.Request) (*http.Response, error) {
				cancel()
				<-request.Context().Done()
				return nil, request.Context().Err()
			})
		}, "reason=request_failed", context.Canceled},
		// The answer arrives, but its context is gone when it is applied.
		{"canceled with the answer", "", func(cancel context.CancelFunc) http.RoundTripper {
			return &zoneForecastFake{answer: func(*http.Request) (int, string, error) {
				cancel()
				return 200, cfAnswerBoth(), nil
			}}
		}, "chameleon calibration persist: ", context.Canceled},
		{"timed out", "1000", func(context.CancelFunc) http.RoundTripper {
			return cfTransport(func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return nil, request.Context().Err()
			})
		}, "reason=request_failed", context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, _ := newCFBackfillHarness(t)
			t.Setenv("OSI_CLOUD_REST_TIMEOUT_MS", c.timeout)
			before := cpEverything(h)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := h.b.fetchPeerCalibrations(ctx, c.transport(cancel), cfClock)
			cfRefused(t, err)
			if !strings.Contains(err.Error(), c.want) || c.cause != nil && !errors.Is(err, c.cause) {
				t.Errorf("error %v, want %q and %v", err, c.want, c.cause)
			}
			if after := cpEverything(h); after != before {
				t.Errorf("a failed lookup changed the database:\n%s\n%s", before, after)
			}
		})
	}
}

func TestChameleonFetchAnswerWithoutArrays(t *testing.T) {
	for _, c := range []struct{ name, body string }{
		{"empty", ""},
		{"not JSON", "<html>synthetic</html>"},
		{"cut off JSON", `{"not_found":["` + cfMissing + `"`},
		{"null", "null"},
		{"a string", `"synthetic"`},
		{"an array", `["` + cfMissing + `"]`},
		{"an empty object", `{}`},
		{"lists of another type", `{"calibrations":{},"not_found":"` + cfMissing + `"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, _ := newCFBackfillHarness(t)
			before := cpEverything(h)
			fake := cfAnswer(200, c.body)
			cfFetch(h, fake)
			if len(fake.requests) != 1 {
				t.Errorf("%d requests", len(fake.requests))
			}
			if after := cpEverything(h); after != before {
				t.Errorf("the database changed:\n%s\n%s", before, after)
			}
		})
	}
}

func TestChameleonFetchApplies(t *testing.T) {
	for _, status := range []int{200, 201, 299} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h, linked, unlinked := newCFBackfillHarness(t)
			fake := &zoneForecastFake{answer: func(*http.Request) (int, string, error) {
				// Neither the write lock nor the only connection is held.
				if h.b.writes.TryLock() {
					h.b.writes.Unlock()
				} else {
					t.Error("the write lock is held during the request")
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if _, err := h.b.db.ExecContext(ctx, "UPDATE users SET username=username WHERE id=1"); err != nil {
					t.Errorf("a write during the request: %v", err)
				}
				return status, cfAnswerBoth(), nil
			}}
			// The second reading of the clock stamps the answer.
			at := cpNow
			clock := func() time.Time {
				now := at
				at = at.Add(5 * time.Second)
				return now
			}
			if err := h.b.fetchPeerCalibrations(t.Context(), fake, clock); err != nil {
				t.Fatal(err)
			}
			const applied = "2026-12-14T12:35:01.789Z"
			if got := cfRequested(t, fake); !slices.Equal(got, []string{cfMissing, cbArray}) {
				t.Errorf("requested %v", got)
			}
			h.rows(`SELECT sensor1_b AS b, fetched_at FROM chameleon_calibrations WHERE array_id='`+cbArray+`'`,
				`[{"b":2,"fetched_at":"`+applied+`"}]`)
			h.rows(cpMisses, `[{"array_id":"`+cfMissing+`","last_tried":"`+applied+`","reason":"not_found"}]`)
			h.rows(cpStatuses, `[{"array_id":"`+cbArray+`","status":"calibrated"},
				{"array_id":"`+cbArray+`","status":"calibrated"},{"array_id":"`+cbOtherArray+`","status":null},
				{"array_id":"`+cfMissing+`","status":"unknown"}]`)
			h.rows(cbTension, cpFilled)
			h.rows(cpDataKeys, cbDirtyKeys(linked, unlinked))

			// The calibration and the miss leave nothing to ask for.
			again := cfAnswer(200, `{}`)
			cfFetch(h, again)
			if len(again.requests) != 0 {
				t.Errorf("a second lookup asked for %v", cfRequested(t, again))
			}
		})
	}
}
