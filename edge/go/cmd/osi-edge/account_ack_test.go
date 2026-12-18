package main

import (
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Capture every column, including the old delivered answer and ledger row.
// The last pending answer is beyond a relay batch and has no event UUID.
func accountAckFixture(t *testing.T) (*cycleRig, *unlinkRecorder, func(string)) {
	t.Helper()
	h, f := linkFixture(t)
	historyRun(t, h.b,
		`INSERT INTO applied_commands(command_id,device_eui,command_type,result,applied_at) VALUES('9','A840410000000001','CLOSE','APPLIED','old')`,
		`INSERT INTO command_ack_outbox(command_id,payload_json,created_at,delivered_at,last_error) VALUES('9','history','old','sent','prior')`)
	h.queueAck("1", `{"commandId":1,"eventUuid":"`+ownerEvent+`","result":"APPLIED"}`, 1)
	for i := 2; i <= 51; i++ {
		id := strconv.Itoa(i)
		h.queueAck(id, `{"commandId":`+id+`,"result":"APPLIED"}`, i%7)
	}
	const table = "command_ack_outbox"
	acks := transportTables(t, h.b, true, table)
	ledger := transportTables(t, h.b, true, "applied_commands")
	return h, f, func(reason string) {
		t.Helper()
		if reason != "" {
			// SELECT rowid,* in seed order. Only delivered_at and last_error change.
			for _, row := range acks[1:] {
				row[5], row[7] = "2026-01-02T12:00:00.000Z", "dead_letter: "+reason
			}
		}
		if !reflect.DeepEqual(acks, transportTables(t, h.b, true, table)) ||
			!reflect.DeepEqual(ledger, transportTables(t, h.b, true, "applied_commands")) {
			t.Fatal("unexpected command history or queue change", reason)
		}
		h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='retained'", "1")
	}
}

func TestAccountLinkAckOwner(t *testing.T) {
	for _, edit := range []string{"", "linked=0", "server_url='https://other.invalid'", "cloud_user_id='71'",
		"gateway_device_eui='A840410000000002'", "installation_uuid='" + grantUser + "'"} {
		h, _, check := accountAckFixture(t)
		// Rotate both the token and link time even when the owner stays the same.
		h.b.accountChanges.link.transport = cycleAnswer(200, strings.Replace(linkAccepted, `"user_id":73`, `"user_id":42`, 1))
		if edit == "" {
			h.b.historyExec(t, "UPDATE sync_link_state SET gateway_device_eui=lower(gateway_device_eui) WHERE peer_node='cloud'")
		} else {
			h.b.historyExec(t, "UPDATE sync_link_state SET "+edit+" WHERE peer_node='cloud'")
		}
		h.postAccount(strings.Replace(linkInput, "/path/", "/", 1), 200)
		h.check("SELECT server_sync_token FROM users WHERE id=1", "fixture-new")
		if edit == "" {
			check("")
		} else {
			check("account_owner_changed")
		}
	}
}

func TestAccountLinkAckGuarded(t *testing.T) {
	h, _, check := accountAckFixture(t)
	historyRun(t, h.b, membershipSWTPolicy, "UPDATE irrigation_policies SET enabled=0")
	reply := strings.Replace(linkAccepted, "{", `{"installationUuid":"`+grantAdmin+`","supportedSyncCapabilities":["conditional_irrigation_v1"],`, 1)
	h.b.accountChanges.link.transport = cycleAnswer(200, reply)
	h.postAccount(linkInput, 200)
	check("account_owner_changed")
}

func TestAccountUnlinkAckRestart(t *testing.T) {
	h, f, check := accountAckFixture(t)
	h.unlink(h.admin, 200)
	check("account_unlinked")
	f.queued = false // The disposable restart request has been consumed.
	h.postAccount(linkInput, 200)
	check("account_unlinked")

	path := h.b.db.path
	if err := h.b.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h.b = &backend{db: db}
	h.flushAcks(cfTransport(cycleUnexpected))
	// Prove the new peer really can relay, including a reused command number.
	h.queueAck("9", `{"commandId":9,"result":"NACKED"}`, 0)
	calls := 0
	h.flushAcks(cfTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if body := jwrJSON(t, cycleBody(t, r)); body != `{"acks":[{"commandId":9,"result":"NACKED"}]}` {
			t.Fatal(body)
		}
		return cycleReply(200, `{"results":[{"commandId":9,"status":"ACKED"}]}`), nil
	}))
	if calls != 1 {
		t.Fatal("new peer relay calls", calls)
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "0")
}

func TestAccountLinkAckRollback(t *testing.T) {
	for _, unlink := range []bool{false, true} {
		for _, fault := range []string{"RAISE(ABORT,'retirement failed')", "RAISE(IGNORE)", "late"} {
			h, f, check := accountAckFixture(t)
			before := f.config
			if fault == "late" {
				f.fail = "mismatch" // Configuration persistence follows the SQL mutations.
			} else {
				h.b.historyExec(t, "CREATE TEMP TRIGGER ack_fault BEFORE UPDATE ON command_ack_outbox WHEN OLD.command_id='51' BEGIN SELECT "+fault+"; END")
			}
			if unlink {
				h.unlink(h.admin, 500)
			} else {
				h.postAccount(linkInput, 500)
			}
			check("")
			h.check("SELECT cloud_user_id"+linkCloud+" AND linked=1", "42")
			h.check("SELECT server_sync_token FROM users WHERE id=1", "synthetic")
			if f.fail != "" || f.config != before || f.journal != nil || f.queued {
				t.Fatal("failed change escaped rollback", unlink, fault)
			}
		}
	}
}
