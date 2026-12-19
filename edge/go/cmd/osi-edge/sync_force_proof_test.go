package main

// FORCE_EDGE_SYNC and POST /api/sync/force over verified TLS to the
// loopback stand-in cloud, with the production adapters wireCloud builds:
// the manual sync uses the shared gated transport and the stored sync
// token, never the request's credentials.

import (
	"strings"
	"testing"
)

func TestCloudSyncProofForce(t *testing.T) {
	p := linkedProofRig(t)
	gate, ok := p.b.forceSync.transport.(cloudGate)
	shared, _ := p.b.cloudJobs.transport.(cloudGate)
	if !ok || gate.next != shared.next {
		t.Fatal("wireCloud must install the manual sync on the shared gated transport")
	}
	cloud := p.cloud
	user := jwrDB(t, p.b, "SELECT id FROM users WHERE auth_mode='server'")
	gateway := "/api/v1/sync/gateways/" + jwrTestGateway + "/pending-commands"
	cloud.mu.Lock()
	cloud.pending = `[{"commandId":61,"commandType":"FORCE_EDGE_SYNC","eventUuid":"fs61","payload":{"cloudUserId":` + user + `}}]`
	cloud.mu.Unlock()

	before := cloud.count()
	p.tick("sync-pending-commands")
	p.b.forceSync.internal.Wait()
	got := cloud.seen()[before:]
	want := []string{"GET " + gateway, "POST /auth/refresh-sync", "POST " + bootstrapPath, "POST " + cyclePath, "GET " + gateway}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal(got)
	}
	p.check("SELECT result FROM applied_commands WHERE command_id='61'", "APPLIED")
	p.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.status') FROM command_ack_outbox WHERE command_id='61'", "APPLIED ACKED")
	t.Logf("force: the timer's FORCE_EDGE_SYNC answered and ran one manual sync over verified TLS: %v", got)

	before = cloud.count()
	got2 := p.request(t, "POST", forcePath, p.admin, "", 200)
	jwrWant(t, got2, "true", "success")
	// The outbox is empty now: no delivery request.
	if seen := cloud.seen()[before:]; strings.Join(seen, ",") != strings.Join([]string{want[1], want[2], want[4]}, ",") {
		t.Fatal(seen)
	}
	p.check("SELECT count(*) FROM applied_commands WHERE command_id='61'", "1")
	cloud.mu.Lock()
	failures := append([]string(nil), cloud.failures...)
	cloud.mu.Unlock()
	if len(failures) != 0 {
		t.Fatal(failures)
	}
}
