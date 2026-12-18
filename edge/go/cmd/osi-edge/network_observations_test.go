package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
)

// GET /api/network/observations through the normal router, over the network
// PUTs' disposable seed copy and a radio.db beside it that the passive capture
// fills with synthetic uplinks.

// The path, and a fixed window around the fixed capture times.
const (
	networkObservationsTestDay    = "?from=2026-09-22T00:00:00Z&to=2026-09-23T00:00:00Z"
	networkObservationsTestTarget = networkObservationsPath + networkObservationsTestDay
)

func newNetworkObservationsTest(t *testing.T, scoped string) *networkWriteTest {
	t.Helper()
	t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "1")
	t.Setenv("DEVICE_EUI", networkWriteGateway)
	f := newNetworkWriteTest(t, scoped)
	t.Cleanup(func() { f.b.radio.close() })
	return f
}

// sub is the same fixture reporting to a subtest.
func (f *networkWriteTest) sub(t *testing.T) *networkWriteTest {
	return &networkWriteTest{t: t, b: f.b, db: f.db}
}

func (f *networkWriteTest) deliverRadio(eventID, eui, at, receiver string) error {
	body := fmt.Sprintf(`{"deduplicationId":%q,"time":%q,"deviceInfo":{"devEui":%q},"fCnt":4,"fPort":2,`+
		`"rxInfo":[{"gatewayId":%q,"uplinkId":1,"rssi":-93,"snr":7.75}]}`, eventID, at, eui, receiver)
	return f.b.radio.handle(f.b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func (f *networkWriteTest) capture(eventID, eui, at string) {
	f.t.Helper()
	if err := f.deliverRadio(eventID, eui, at, "000000000000000a"); err != nil {
		f.t.Fatal(err)
	}
}

type networkObservationsTestPage struct {
	Rows []struct {
		ID         float64 `json:"id"`
		DevEUI     string  `json:"deveui"`
		EventID    string  `json:"deduplication_id"`
		Metadata   string  `json:"metadata_json"`
		Generation float64 `json:"dirty_generation"`
	}
	Truncated  bool
	NextOffset *float64
	From, To   string
}

func (f *networkWriteTest) page(user, query string) networkObservationsTestPage {
	f.t.Helper()
	body := f.want(user, "GET", networkObservationsPath+query, "", 200, `{"rows":[`)
	var page networkObservationsTestPage
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		f.t.Fatalf("%v: %s", err, body)
	}
	return page
}

func (p networkObservationsTestPage) devices() []string {
	var out []string
	for _, row := range p.Rows {
		out = append(out, row.DevEUI)
	}
	return out
}

func (p networkObservationsTestPage) events() string {
	var out []string
	for _, row := range p.Rows {
		out = append(out, row.EventID)
	}
	return strings.Join(out, " ")
}

func (f *networkWriteTest) radioPath() string {
	return filepath.Join(filepath.Dir(f.db.path), "radio.db")
}

func TestNetworkObservationsCaptureToGet(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	const at = "2026-09-22T15:36:28.199Z"
	f.capture("first", networkWriteOwn, at)

	body := f.want("alice", "GET", networkObservationsTestTarget, "", 200, "")
	head := `{"rows":[{"id":1,"installation_uuid":"` + networkWriteInstallID + `","deveui":"` + networkWriteOwn +
		`","recorded_at":"` + at + `","deduplication_id":"first","metadata_json":"{`
	tail := `","dirty_generation":1}],"truncated":false,"nextOffset":null,"from":"2026-09-22T00:00:00.000Z","to":"2026-09-23T00:00:00.000Z"}`
	if !strings.HasPrefix(body, head) || !strings.HasSuffix(body, tail) {
		t.Fatalf("body %s", body)
	}

	// A second receiver of the same event merges into the row the GET returns.
	if err := f.deliverRadio("first", networkWriteOwn, at, "000000000000000b"); err != nil {
		t.Fatal(err)
	}
	page := f.page("alice", networkObservationsTestDay)
	if len(page.Rows) != 1 || page.Rows[0].Generation != 2 {
		t.Fatalf("rows %+v", page.Rows)
	}
	for _, fragment := range []string{`"gateway_id":"000000000000000A"`, `"gateway_id":"000000000000000B"`, `"rssi_dbm":-93`} {
		if !strings.Contains(page.Rows[0].Metadata, fragment) {
			t.Errorf("metadata %s lacks %s", page.Rows[0].Metadata, fragment)
		}
	}

	// A new process reads the same store.
	before := f.want("alice", "GET", networkObservationsTestTarget, "", 200, "")
	if err := f.b.radio.close(); err != nil {
		t.Fatal(err)
	}
	f.b.radio = radioIngest{}
	if after := f.want("alice", "GET", networkObservationsTestTarget, "", 200, ""); after != before {
		t.Errorf("reopened store: %s, want %s", after, before)
	}
}

func TestNetworkObservationsVisibility(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	for i, eui := range []string{networkWriteOwn, networkWriteForeign, networkWriteWeather, networkWriteElsewhere, networkWriteUnassigned} {
		f.capture(eui, eui, fmt.Sprintf("2026-09-22T10:0%d:00.000Z", 5-i))
	}
	const (
		own, foreign, weather  = networkWriteOwn, networkWriteForeign, networkWriteWeather
		elsewhere, unassigned  = networkWriteElsewhere, networkWriteUnassigned
		named, bracketed       = "&deviceEuis=", "&deviceEuis[]="
		otherGateway, notFound = "device belongs to another gateway", "device not found"
	)
	for _, c := range []struct {
		name, scoped, user, query string
		status                    int
		refusal                   string
		devices                   []string
	}{
		{"researcher implicit", "1", "alice", "", 200, "", []string{own, weather, unassigned}},
		{"one plain value stays implicit", "1", "alice", named + foreign, 200, "", []string{own, weather, unassigned}},
		{"viewer may read", "1", "viewer", "", 200, "", []string{foreign, weather}},
		{"scoped admin has no wildcard", "1", "admin", "", 200, "", []string{weather}},
		{"repeated names", "1", "alice", named + own + named + weather, 200, "", []string{own, weather}},
		{"bracket name is trimmed", "1", "alice", bracketed + "%20a840410000000001%20", 200, "", []string{own}},
		{"named foreign", "1", "alice", bracketed + foreign, 403, "forbidden", nil},
		{"named on another gateway", "1", "alice", bracketed + elsewhere, 403, otherGateway, nil},
		{"named missing", "1", "alice", bracketed + "A8404100000000FF", 404, notFound, nil},
		{"one bad name refuses all", "1", "alice", bracketed + own + bracketed + "nope", 400, "invalid device EUI", nil},
		{"empty bracket value", "1", "alice", bracketed, 400, "invalid device EUI", nil},
		{"legacy implicit", "0", "alice", "", 200, "", []string{own, foreign, weather, unassigned}},
		{"legacy named foreign", "0", "alice", bracketed + foreign, 200, "", []string{foreign}},
		{"legacy named on another gateway", "0", "alice", bracketed + elsewhere, 403, otherGateway, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", c.scoped)
			sub := f.sub(t)
			query := networkObservationsTestDay + c.query
			if c.status != 200 {
				sub.want(c.user, "GET", networkObservationsPath+query, "", c.status, `{"error":"`+c.refusal+`"}`)
				return
			}
			if got := sub.page(c.user, query).devices(); !slices.Equal(got, c.devices) {
				t.Errorf("devices %v, want %v", got, c.devices)
			}
		})
	}
}

func TestNetworkObservationsPaging(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	// b and c share a time: the later row comes first.
	for _, row := range [][2]string{{"a", "10:00"}, {"b", "10:01"}, {"c", "10:01"}, {"d", "10:02"}} {
		f.capture(row[0], networkWriteOwn, "2026-09-22T"+row[1]+":00.000Z")
	}
	for _, c := range []struct {
		name, query, events string
		next                float64 // 0: the last page
	}{
		{"everything", "", "d c b a", 0},
		{"first page", "&limit=3", "d c b", 3},
		{"last page", "&limit=3&offset=3", "a", 0},
		{"middle page", "&limit=2&offset=1", "c b", 3},
		{"limit equal to the rows", "&limit=4", "d c b a", 0},
		{"zero limit is the default", "&limit=0", "d c b a", 0},
		{"negative limit is one", "&limit=-7", "d", 1},
		{"fractional limit", "&limit=2.9", "d c", 2},
		{"text limit", "&limit=abc", "d c b a", 0},
		{"negative offset", "&offset=-5", "d c b a", 0},
		{"fractional offset", "&offset=1.9", "c b a", 0},
		{"offset past the end", "&offset=100", "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			page := f.sub(t).page("alice", networkObservationsTestDay+c.query)
			var next float64
			if page.NextOffset != nil {
				next = *page.NextOffset
			}
			if page.events() != c.events || next != c.next || page.Truncated != (c.next != 0) {
				t.Errorf("events %q next %v truncated %t, want %q next %v", page.events(), next, page.Truncated, c.events, c.next)
			}
		})
	}
	t.Run("bounds are inclusive", func(t *testing.T) {
		page := f.sub(t).page("alice", "?from=2026-09-22T10:01:00Z&to=2026-09-22T10:01:00Z")
		if page.events() != "c b" {
			t.Errorf("events %q", page.events())
		}
	})
}

func TestNetworkObservationsWindow(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	now := time.Now()
	ago := func(age time.Duration) string { return jsdate.ISOString(now.Add(-age)) }
	f.capture("new", networkWriteOwn, ago(10*time.Minute))
	f.capture("older", networkWriteOwn, ago(2*time.Hour))
	f.capture("old", networkWriteOwn, ago(48*time.Hour))
	f.capture("ancient", networkWriteOwn, ago(40*24*time.Hour))

	const invalid = "invalid observation window"
	for _, c := range []struct {
		name, query, events string
		span                time.Duration // 0: not checked
		status              int
	}{
		{"default", "", "new older", 24 * time.Hour, 200},
		{"one hour", "?hours=1", "new", time.Hour, 200},
		{"zero hours is the default", "?hours=0", "new older", 24 * time.Hour, 200},
		{"negative hours is one", "?hours=-3", "new", time.Hour, 200},
		{"three days", "?hours=72", "new older old", 72 * time.Hour, 200},
		{"hours are capped", "?hours=5000", "new older old", 720 * time.Hour, 200},
		{"text hours is the default", "?hours=abc", "new older", 24 * time.Hour, 200},
		{"from only", "?from=" + ago(3*time.Hour), "new older", 0, 200},
		{"to only", "?to=" + ago(time.Hour), "older", 0, 200},
		{"thirty days", "?from=2026-08-01T00:00:00.000Z&to=2026-08-31T00:00:00.000Z", "", 30 * 24 * time.Hour, 200},
		{"over thirty days", "?from=2026-08-01T00:00:00.000Z&to=2026-08-31T00:00:00.001Z", "", 0, 400},
		{"reversed", "?from=2026-09-23T00:00:00Z&to=2026-09-22T00:00:00Z", "", 0, 400},
		{"unreadable from", "?from=abc", "", 0, 400},
		{"unreadable to", "?to=abc", "", 0, 400},
		{"empty from", "?from=", "", 0, 400},
	} {
		t.Run(c.name, func(t *testing.T) {
			sub := f.sub(t)
			if c.status != 200 {
				sub.want("alice", "GET", networkObservationsPath+c.query, "", c.status, `{"error":"`+invalid+`"}`)
				return
			}
			page := sub.page("alice", c.query)
			if page.events() != c.events {
				t.Errorf("events %q, want %q", page.events(), c.events)
			}
			from, fromOK := jsdate.Parse(page.From, time.UTC)
			to, toOK := jsdate.Parse(page.To, time.UTC)
			if !fromOK || !toOK || (c.span != 0 && to.Sub(from) != c.span) {
				t.Errorf("window %s to %s, want %s", page.From, page.To, c.span)
			}
		})
	}
}

func TestNetworkObservationsUnavailable(t *testing.T) {
	const empty = `{"rows":[],"truncated":false,"nextOffset":null,"from":"2026-09-22T00:00:00.000Z","to":"2026-09-23T00:00:00.000Z"}`
	marker := func(f *networkWriteTest) {
		f.exec(`INSERT INTO radio_store_identity(singleton_id,radio_store_uuid,installation_uuid,state,created_at,updated_at)
			VALUES (1,'synthetic-store',?,'ACTIVE','2026-01-01','2026-01-01')`, networkWriteInstallID)
	}
	absent := func(f *networkWriteTest) {
		f.t.Helper()
		if _, err := os.Stat(f.radioPath()); !os.IsNotExist(err) {
			f.t.Errorf("radio.db: %v", err)
		}
	}
	refused := func(f *networkWriteTest, status int, text string) {
		f.t.Helper()
		f.want("alice", "GET", networkObservationsTestTarget, "", status, `{"error":"`+text)
	}
	for _, c := range []struct {
		name string
		run  func(*networkWriteTest)
	}{
		{"capture disabled", func(f *networkWriteTest) {
			f.t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "0")
			refused(f, 503, `radio observations unavailable"}`)
			absent(f)
			if got := f.value("SELECT count(*) FROM radio_store_identity"); got != "0" {
				f.t.Errorf("markers %s", got)
			}
		}},
		{"capture disabled, nothing visible", func(f *networkWriteTest) {
			f.t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "0")
			f.exec("UPDATE devices SET deleted_at='2020-01-02'")
			if got := f.want("alice", "GET", networkObservationsTestTarget, "", 200, ""); got != empty {
				f.t.Errorf("body %s", got)
			}
		}},
		{"no current gateway", func(f *networkWriteTest) {
			f.t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "0")
			f.exec("UPDATE installation_identity SET current_gateway_device_eui=NULL")
			refused(f, 503, `active installation unavailable"}`)
		}},
		{"installation in recovery", func(f *networkWriteTest) {
			f.exec("UPDATE installation_identity SET recovery_state='BLOCKED', recovery_operation_uuid='op'")
			refused(f, 503, `network_api_unavailable"}`)
			// The flow refuses before it reads the token.
			f.want("", "GET", networkObservationsTestTarget, "", 503, "network_api_unavailable")
			absent(f)
		}},
		{"no gateway identity", func(f *networkWriteTest) {
			f.t.Setenv("DEVICE_EUI", "")
			refused(f, 503, `network_api_unavailable"}`)
			absent(f)
		}},
		{"first read creates the store", func(f *networkWriteTest) {
			if got := f.want("alice", "GET", networkObservationsTestTarget, "", 200, ""); got != empty {
				f.t.Errorf("body %s", got)
			}
			if got := f.value("SELECT state FROM radio_store_identity"); got != "ACTIVE" {
				f.t.Errorf("marker %s", got)
			}
		}},
		{"unmarked file", func(f *networkWriteTest) {
			writeFixture(f.t, f.radioPath(), nil)
			refused(f, 500, `radio store identity marker missing; recovery required"}`)
			if info, err := os.Stat(f.radioPath()); err != nil || info.Size() != 0 {
				f.t.Errorf("existing file changed: %v", err)
			}
		}},
		{"marker without file", func(f *networkWriteTest) {
			marker(f)
			refused(f, 500, `radio store file missing; recovery required"}`)
			absent(f)
		}},
		{"foreign file", func(f *networkWriteTest) {
			f.capture("kept", networkWriteOwn, "2026-09-22T10:00:00.000Z")
			if err := f.b.radio.close(); err != nil {
				f.t.Fatal(err)
			}
			f.b.radio = radioIngest{}
			f.exec("UPDATE radio_store_identity SET radio_store_uuid='other'")
			refused(f, 500, `radio store identity mismatch"}`)
		}},
		{"closed store", func(f *networkWriteTest) {
			if err := f.b.radio.close(); err != nil {
				f.t.Fatal(err)
			}
			refused(f, 500, `radio store is closed"}`)
			absent(f)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.run(newNetworkObservationsTest(t, "1"))
		})
	}
}

func TestNetworkObservationsRoute(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	const missing = "network API route not found"
	for _, c := range []struct {
		name, user, method, path string
		status                   int
		fragment                 string
	}{
		{"no token", "", http.MethodGet, networkObservationsPath, 401, `{"error":"Unauthorized"}`},
		{"forged token", "forged", http.MethodGet, networkObservationsPath, 401, `{"error":`},
		{"trailing slash", "alice", http.MethodGet, networkObservationsPath + "/", 404, missing},
		{"other case", "alice", http.MethodGet, "/api/network/Observations", 404, missing},
		{"head", "alice", http.MethodHead, networkObservationsPath, 404, missing},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.sub(t).want(c.user, c.method, c.path, "", c.status, c.fragment)
		})
	}
}

// Reads run beside the history lane's captures; the close waits for them and
// nothing reopens the store afterwards.
func TestNetworkObservationsConcurrentCaptureAndClose(t *testing.T) {
	f := newNetworkObservationsTest(t, "1")
	token := f.token("alice")
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 5 {
				if w := f.serve("GET", networkObservationsPath, token, ""); w.Code != 200 {
					t.Errorf("GET = %d %s", w.Code, w.Body.String())
					return
				}
			}
		}()
	}
	for i := range 20 {
		f.capture(fmt.Sprint(i), networkWriteOwn, jsdate.ISOString(time.Now().Add(-time.Minute)))
	}
	readers.Wait()
	if n := len(f.page("alice", "").Rows); n != 20 {
		t.Fatalf("%d rows", n)
	}
	if err := f.b.radio.close(); err != nil {
		t.Fatal(err)
	}
	f.want("alice", "GET", networkObservationsPath, "", 500, "radio store is closed")
	err := f.deliverRadio("late", networkWriteOwn, jsdate.ISOString(time.Now()), "000000000000000a")
	if err == nil || !strings.Contains(err.Error(), "radio store is closed") {
		t.Errorf("capture after close: %v", err)
	}
}
