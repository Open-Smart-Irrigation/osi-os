package main

// Item 5 review follow-up (Neon B5): a cloud STREGA registration binds the
// claimant's user_uuid inside the claim transaction. cs-reg-cloud-fn passes
// authorization { userId, userUuid: the command's userUuid } to
// claim.applyStregaClaim, also when the user was found through the
// cloud_user_id fallback, and assertAuthorizationTx refuses a different
// user_uuid with claim_authorization_changed at step db; the device this
// command created in ChirpStack is deleted (flows.json cs-reg-cloud-fn
// 193-218, 406-428; osi-valve-control/claim.js 33-43 at de8abaa0). The local
// HTTP claim passes no UUID. ChirpStack is the loopback registry fake.

import (
	"strings"
	"testing"
)

func TestSyncPendingStockRegisterStregaClaimant(t *testing.T) {
	const eui = "A84041000000000E"
	created := "get " + eui + "|create " + eui + " fixture-actuators fixture-strega|getKeys " + eui + "|createKeys " + eui
	for _, c := range []struct {
		name, uuid string
		change     bool
	}{
		{"control", "u-linked", false},
		{"fallback", "u-unmapped", false},
		{"changed", "u-linked", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newDispatchJobs(t)
			radio := startRegistryRadio(t)
			t.Setenv("CHIRPSTACK_APP_ACTUATORS", "fixture-actuators")
			t.Setenv("CHIRPSTACK_PROFILE_STREGA", "fixture-strega")
			historyRun(t, d.b, linkedUser)
			if c.change {
				// The claimant's identity changes while ChirpStack provisions,
				// between the principal lookup and the claim transaction.
				radio.afterKeys = func() {
					if _, err := d.b.db.ExecContext(t.Context(), "UPDATE users SET user_uuid='u-replaced' WHERE id=50"); err != nil {
						t.Error(err)
					}
				}
			}
			item := strings.Replace(strings.Replace(registerItem(96, eui, `,"cloudUserId":7`), "KIWI_SENSOR", "STREGA_VALVE", 1), `"userUuid":"u-linked"`, `"userUuid":"`+c.uuid+`"`, 1)
			stockPoll(d.cycleRig, item)
			calls := strings.Join(radio.took(), "|")
			if c.name == "control" {
				if calls != created {
					t.Fatal(calls)
				}
				d.check("SELECT user_id||' '||type_id FROM devices WHERE deveui='"+eui+"'", "50 STREGA_VALVE")
				d.check("SELECT result FROM applied_commands WHERE command_id='96'", "APPLIED")
				return
			}
			if calls != created+"|delete "+eui {
				t.Fatal(calls)
			}
			d.check("SELECT count(*) FROM devices WHERE deveui='"+eui+"'", "0")
			d.check("SELECT count(*) FROM applied_commands", "0")
			ack := jwrDB(t, d.b, pendingAck("96"))
			if !strings.Contains(ack, `"status":"FAILED_RETRYABLE"`) || !strings.Contains(ack, "claim_authorization_changed") {
				t.Fatal(ack)
			}
		})
	}
}
