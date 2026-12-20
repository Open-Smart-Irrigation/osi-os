package main

// POST /api/sync/force over a real loopback HTTP connection: the client
// reads the whole summary while the queued commands still wait for the
// dispatcher, as 0.9 answers at sync-force-response before output 2 runs.
// The queued command then takes effect once, also when the client has
// closed its connection. Synthetic only: httptest's 127.0.0.1 listener and
// the in-process cloud of newForceJobs.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func TestSyncForceRouteResponseBeforeDispatch(t *testing.T) {
	h := newForceJobs(t)
	h.serveForce(`{"commands":[` + flagItem + `]}`)
	srv := httptest.NewServer(h.b)
	// The timer's dispatch holds the dispatcher for the whole exchange.
	h.b.commandDispatch.Lock()
	held := true
	release := func() {
		if held {
			held = false
			h.b.commandDispatch.Unlock()
		}
	}
	defer release()

	type answer struct {
		status int
		length string
		body   []byte
		err    error
	}
	client := &http.Client{Transport: &http.Transport{}}
	got := make(chan answer, 1)
	go func() {
		r, err := http.NewRequest("POST", srv.URL+forcePath, nil)
		if err != nil {
			got <- answer{err: err}
			return
		}
		r.Header.Set("Authorization", h.admin)
		resp, err := client.Do(r)
		if err != nil {
			got <- answer{err: err}
			return
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		// The client goes away before the dispatcher is free.
		client.CloseIdleConnections()
		got <- answer{status: resp.StatusCode, length: resp.Header.Get("Content-Length"), body: body, err: err}
	}()
	var a answer
	select {
	case a = <-got:
	case <-time.After(5 * time.Second):
		release()
		<-got
		srv.Close()
		t.Fatal("the response body did not end while the dispatcher was held")
	}
	if a.err != nil || a.status != 200 || a.length != strconv.Itoa(len(a.body)) {
		t.Fatal(a.status, a.length, len(a.body), a.err)
	}
	summary, err := jsvalue.Parse(a.body)
	if err != nil {
		t.Fatal(err)
	}
	jwrWant(t, summary, "true", "success")
	jwrWant(t, summary, "1", "pendingCommands", "queuedCount")
	// Answered, not yet dispatched.
	h.check(flagRow, "[0,0,0,0,0,9]")
	if n := h.notices(); len(n) != 0 {
		t.Fatal(n)
	}

	release()
	srv.Close() // waits for the handler, and with it the dispatch
	h.check(flagRow, "[1,1,1,1,1,12]")
	if n := h.notices(); len(n) != 1 {
		t.Fatal("effect count", n)
	}
}
