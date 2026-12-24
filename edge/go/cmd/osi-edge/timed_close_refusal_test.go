package main

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const wantTimedCloseRefusal = `{"code":"timed_close_not_allowed","message":"A timed close can reopen the valve. Use plain CLOSE instead."}`

// POST /api/valve/:deveui refuses CLOSE_FOR_DURATION and its aliases with 400
// timed_close_not_allowed after login, scope and input validation, writing and
// sending nothing. Plain CLOSE and timed OPEN stay unchanged.
func TestLocalManualValveTimedCloseRefused(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			h := newStregaHarness(t, scoped, stregaFleet...)

			refusals := []struct {
				name, path, body string
			}{
				{"CLOSE_FOR_DURATION minutes", "/api/valve/" + stregaValveEUI, `{"action":"CLOSE_FOR_DURATION","duration_minutes":5}`},
				{"CLOSEFOR minutes", "/api/valve/" + stregaValveEUI, `{"action":"CLOSEFOR","duration_minutes":10}`},
				{"CLOSE_FOR seconds", "/api/valve/" + stregaValveEUI, `{"action":"CLOSE_FOR","duration_seconds":300}`},
				{"trimmed lowercase durationMinutes", "/api/valve/" + stregaValveEUI, `{"action":" close_for_duration ","durationMinutes":1}`},
				{"query string", "/api/valve/" + stregaValveEUI + "?action=CLOSE_FOR_DURATION&duration_minutes=5", ``},
				{"non-valve device refused at ingress", "/api/valve/" + stregaSoilEUI, `{"action":"CLOSE_FOR_DURATION","duration_minutes":5}`},
			}
			for _, tc := range refusals {
				t.Run(tc.name, func(t *testing.T) {
					sh := h
					sh.t = t
					before := sh.snapshot()
					w := sh.send(http.MethodPost, sh.bearer("owner"), tc.path, "application/json", tc.body)
					sh.expect(w, 400, wantTimedCloseRefusal)
					if after := sh.snapshot(); after != before {
						t.Fatalf("timed close wrote to DB:\n%s\n%s", before, after)
					}
					if calls := sh.radio.take(); len(calls) != 0 {
						t.Fatalf("timed close sent radio frames: %v", calls)
					}
				})
			}

			// Login, scope and input errors still happen before the timed-close refusal.
			t.Run("preceding errors unchanged", func(t *testing.T) {
				sh := h
				sh.t = t
				sh.radio.take()
				before := sh.snapshot()
				w := sh.send(http.MethodPost, "", "/api/valve/"+stregaValveEUI, "application/json", `{"action":"CLOSE_FOR_DURATION","duration_minutes":5}`)
				if w.Code != 401 {
					t.Fatalf("missing auth: %d %s", w.Code, w.Body.String())
				}
				for _, tc := range []struct{ body, want string }{
					{`{"action":"CLOSE_FOR_DURATION"}`, `{"message":"duration_minutes must be a positive integer"}`},
					{`{"action":"CLOSE_FOR_DURATION","duration_minutes":0}`, `{"message":"duration_minutes must be a positive integer"}`},
					{`{"action":"CLOSE_FOR_DURATION","duration_minutes":256}`, `{"message":"duration_minutes must be between 1 and 255"}`},
					{`{"action":"CLOSE_FOR_DURATION","duration_seconds":90}`, `{"message":"duration_seconds must be a positive whole-minute duration"}`},
				} {
					w = sh.send(http.MethodPost, sh.bearer("owner"), "/api/valve/"+stregaValveEUI, "application/json", tc.body)
					sh.expect(w, 400, tc.want)
				}
				if scoped == "1" {
					w = sh.send(http.MethodPost, sh.bearer("viewer"), "/api/valve/"+stregaValveEUI, "application/json", `{"action":"CLOSE_FOR_DURATION","duration_minutes":5}`)
					sh.expect(w, 403, `{"message":"Forbidden"}`)
					w = sh.send(http.MethodPost, sh.bearer("stranger"), "/api/valve/"+stregaValveEUI, "application/json", `{"action":"CLOSE_FOR_DURATION","duration_minutes":5}`)
					sh.expect(w, 404, `{"message":"device not found"}`)
				}
				if after := sh.snapshot(); after != before {
					t.Fatalf("preceding errors wrote to DB:\n%s\n%s", before, after)
				}
				if calls := sh.radio.take(); len(calls) != 0 {
					t.Fatalf("preceding errors sent radio frames: %v", calls)
				}
			})

			// Plain CLOSE and timed OPEN still succeed and send their frames.
			t.Run("plain close and timed open unchanged", func(t *testing.T) {
				sh := h
				sh.t = t
				w := sh.send(http.MethodPost, sh.bearer("owner"), "/api/valve/"+stregaValveEUI, "application/json", `{"action":"CLOSE"}`)
				if w.Code != 202 {
					t.Fatalf("plain CLOSE: %d %s", w.Code, w.Body.String())
				}
				if calls := sh.radio.take(); len(calls) != 1 || calls[0].port != 1 || calls[0].hex != "30" {
					t.Fatalf("plain CLOSE radio: %+v", calls)
				}

				w = sh.send(http.MethodPost, sh.bearer("owner"), "/api/valve/"+stregaValveEUI, "application/json", `{"action":"OPEN_FOR_DURATION","duration_minutes":5}`)
				if w.Code != 202 {
					t.Fatalf("timed OPEN: %d %s", w.Code, w.Body.String())
				}
				if calls := sh.radio.take(); len(calls) != 1 || calls[0].port != 2 || calls[0].hex != "4105" {
					t.Fatalf("timed OPEN radio: %+v", calls)
				}
			})
		})
	}
}

// PUT /api/devices/:deveui/strega/timed-action refuses action CLOSE with 400
// timed_close_not_allowed after login, input and scope checks, writing and
// sending nothing. Timed OPEN, partial opening and flushing stay unchanged.
func TestLocalStregaTimedActionCloseRefused(t *testing.T) {
	const wantInput = `{"message":"Timed action requires OPEN or CLOSE, seconds/minutes/hours, and an amount between 1 and 255"}`
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			h := newStregaHarness(t, scoped, stregaFleet...)

			for _, tc := range []struct{ name, eui, body string }{
				{"CLOSE seconds", stregaValveEUI, `{"action":"CLOSE","unit":"seconds","amount":30}`},
				{"CLOSE minutes", stregaValveEUI, `{"action":"CLOSE","unit":"minutes","amount":5}`},
				{"lowercase close hours", stregaValveEUI, `{"action":"close","unit":"hours","amount":2}`},
				{"trimmed close", stregaValveEUI, `{"action":" close ","unit":"MINUTES","amount":1}`},
				{"non-valve device refused at ingress", stregaSoilEUI, `{"action":"CLOSE","unit":"minutes","amount":2}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					sh := h
					sh.t = t
					sh.refuse(stregaRoute{"timed-action", tc.body}, "owner", tc.eui, 400, wantTimedCloseRefusal)
				})
			}

			t.Run("preceding errors unchanged", func(t *testing.T) {
				sh := h
				sh.t = t
				sh.radio.take()
				before := sh.snapshot()
				w := sh.send(http.MethodPut, "", "/api/devices/"+stregaValveEUI+"/strega/timed-action", "application/json", `{"action":"CLOSE","unit":"minutes","amount":2}`)
				if w.Code != 401 {
					t.Fatalf("missing auth: %d %s", w.Code, w.Body.String())
				}
				for _, body := range []string{
					`{"action":"CLOSE","unit":"minutes","amount":0}`,
					`{"action":"CLOSE","unit":"minutes","amount":256}`,
					`{"action":"CLOSE","unit":"minutes","amount":1.5}`,
					`{"action":"CLOSE","unit":"days","amount":2}`,
					`{"action":"CLOSE","unit":"minutes"}`,
				} {
					sh.refuse(stregaRoute{"timed-action", body}, "owner", stregaValveEUI, 400, wantInput)
				}
				if scoped == "1" {
					sh.refuse(stregaRoute{"timed-action", `{"action":"CLOSE","unit":"minutes","amount":2}`}, "viewer", stregaValveEUI, 403, `{"message":"Forbidden"}`)
					sh.refuse(stregaRoute{"timed-action", `{"action":"CLOSE","unit":"minutes","amount":2}`}, "stranger", stregaValveEUI, 404, `{"message":"Device not found"}`)
				}
				if after := sh.snapshot(); after != before {
					t.Fatalf("preceding errors wrote to DB:\n%s\n%s", before, after)
				}
				if calls := sh.radio.take(); len(calls) != 0 {
					t.Fatalf("preceding errors sent radio frames: %v", calls)
				}
			})

			t.Run("timed open, partial opening and flushing unchanged", func(t *testing.T) {
				sh := h
				sh.t = t
				sh.accept(stregaRoute{"timed-action", `{"action":"OPEN","unit":"minutes","amount":2}`}, "owner", stregaValveEUI)
				sh.accept(stregaRoute{"partial-opening", `{"action":"OPEN","percentage":50}`}, "owner", stregaMotorEUI)
				sh.accept(stregaRoute{"partial-opening", `{"action":"CLOSE","percentage":40}`}, "owner", stregaMotorEUI)
				sh.accept(stregaRoute{"flushing", `{"returnPosition":"OPEN","percentage":25}`}, "owner", stregaMotorEUI)
				sh.accept(stregaRoute{"flushing", `{"returnPosition":"CLOSE","percentage":20}`}, "owner", stregaMotorEUI)
			})
		})
	}
}

// The cloud path refuses every SET_STREGA_TIMED_ACTION whose action is not OPEN
// with REJECTED_PERMANENT valve_action_not_allowed, without sending a frame or
// writing an expectation, while timed OPEN and plain CLOSE still succeed.
func TestCloudStregaTimedActionNonOpenRefused(t *testing.T) {
	refused := []struct {
		name, fields string
	}{
		{"action CLOSE", `"action":"CLOSE","duration_seconds":120`},
		{"action lowercase close", `"action":"close","duration_seconds":120`},
		{"valveAction CLOSE", `"valveAction":"CLOSE","duration_seconds":120`},
		{"action CLOSE beats valveAction OPEN", `"action":"CLOSE","valveAction":"OPEN","duration_seconds":120`},
		{"action CLOSE_FOR_DURATION", `"action":"CLOSE_FOR_DURATION","duration_seconds":120`},
		{"action TOGGLE", `"action":"TOGGLE","duration_seconds":120`},
		{"missing action", `"duration_seconds":120`},
	}
	for i, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			h := newBoundRig(t)
			t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
			var published []string
			h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
				published = append(published, topic+" "+string(payload))
				return nil
			}}
			id := 610 + i
			item := settingsItem(id, "SET_STREGA_TIMED_ACTION", tc.fields+`,"actor_user_uuid":"`+grantAdmin+`"`)
			radio := startLoopbackRadio(t)
			poll := h.poll(cycleAnswer(200, "["+item+"]"))
			if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
				t.Fatal(err)
			}
			if radio.sent() != 0 {
				t.Fatalf("refused cloud timed action sent %d frames", radio.sent())
			}
			idStr := fmt.Sprintf("%d", id)
			durable := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='"+idStr+"' AND delivered_at IS NULL")
			wantPub := []string{"devices/" + jwrTestGateway + "/command_ack " + durable}
			if !reflect.DeepEqual(published, wantPub) {
				t.Fatalf("published = %v, want %v", published, wantPub)
			}
			h.check("SELECT result||' '||json_extract(result_detail,'$.reason') FROM applied_commands WHERE command_id='"+idStr+"'",
				"REJECTED_PERMANENT valve_action_not_allowed")
			h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='"+idStr+"' AND delivered_at IS NULL",
				"REJECTED_PERMANENT valve_action_not_allowed")
			h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='"+idStr+"'", "0")
		})
	}

	t.Run("timed OPEN and plain CLOSE still succeed", func(t *testing.T) {
		h := newBoundRig(t)
		radio := startLoopbackRadio(t)
		openItem := settingsItem(630, "SET_STREGA_TIMED_ACTION", `"action":"OPEN","duration_seconds":120,"actor_user_uuid":"`+grantAdmin+`"`)
		closeItem := strings.NewReplacer(
			`"commandId":9`, `"commandId":631`,
			`"commandType":"VALVE_COMMAND"`, `"commandType":"CLOSE"`,
			`"action":"OPEN_FOR_DURATION"`, `"action":"CLOSE"`,
			`abcdef01-2345-6789-abcd-0123456789ab`, `abcdef01-2345-6789-abcd-0123456789ac`,
		).Replace(actorInput)
		poll := h.poll(cycleAnswer(200, "["+openItem+","+closeItem+"]"))
		if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
			t.Fatal(err)
		}
		if radio.sent() != 2 {
			t.Fatalf("sent %d frames, want 2", radio.sent())
		}
		h.check("SELECT result FROM applied_commands WHERE command_id='630'", "APPLIED")
		h.check("SELECT result FROM applied_commands WHERE command_id='631'", "APPLIED")
	})
}
