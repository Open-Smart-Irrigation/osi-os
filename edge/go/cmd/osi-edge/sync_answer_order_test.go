package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// answerSight is what a second, read-only connection to the farm database
// sees at the moment one cloud publish is handed off: rows another process
// would find committed, and the radio calls made so far.
type answerSight struct {
	topic, payload string
	radio          int
	stored         int // command_ack_outbox rows whose payload is the published one
	ledger         int // applied_commands rows for the command
	logged         int // actuator_log rows for the valve
	accepted       int // the command's ACCEPTED transport records holding the stand-in's reply id
	otherAccepted  int // the command's ACCEPTED transport records holding any other or no queue id
}

// acceptedRows counts the command's (?1) committed ACCEPTED transport
// records whose queue_id compares (%s) to ?2: owner entries in
// valve_settings.conditional_control_json (settings path, owner_id is the
// command id) and valve_actuation_expectations.transport_json (cloud timed
// open and VALVE_COMMAND). Both are written with phase ACCEPTED and the
// reply's id only after ChirpStack's reply (enqueueValveFrame), and that id
// exists nowhere else, so a committed row holding it shows the reply came
// first. The published ACK itself carries no queue id: normalizeQueueAck
// keeps a fixed key list.
const acceptedRows = `SELECT
 (SELECT count(*) FROM valve_settings v,
   json_each(CASE WHEN json_valid(v.conditional_control_json) THEN v.conditional_control_json END, '$.opaque') e
  WHERE json_extract(e.value, '$.owner_id') = ?1 AND json_extract(e.value, '$.phase') = 'ACCEPTED'
   AND coalesce(json_extract(e.value, '$.queue_id'), '') %[1]s ?2)
 + (SELECT count(*) FROM valve_actuation_expectations
  WHERE command_id = ?1 AND json_extract(CASE WHEN json_valid(transport_json) THEN transport_json END, '$.phase') = 'ACCEPTED'
   AND coalesce(json_extract(CASE WHEN json_valid(transport_json) THEN transport_json END, '$.queue_id'), '') %[1]s ?2)`

// log records what was committed at publish i (evidence for the packet).
func (s answerSight) log(t *testing.T, i int) {
	t.Helper()
	t.Logf("publish %d %s: radio calls %d, ACK row %d, ledger rows %d, log rows %d, ACCEPTED with the reply id %d, ACCEPTED otherwise %d",
		i, s.topic[strings.LastIndexByte(s.topic, '/')+1:], s.radio, s.stored, s.ledger, s.logged, s.accepted, s.otherAccepted)
}

// watchAnswers replaces the cloud publish with one that records, for each
// publish, what is already committed. It reads through its own connection,
// so a row still inside an open transaction is not counted. reply is the
// queue id the radio stand-in answers with ("" when it refuses).
func watchAnswers(t *testing.T, b *backend, clock func() time.Time, radio func() int, command, reply string) *[]answerSight {
	t.Helper()
	reader, err := sql.Open("sqlite", "file:"+b.db.path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	reader.SetMaxOpenConns(1)
	t.Cleanup(func() { reader.Close() })
	count := func(query string, args ...any) int {
		var n int
		if err := reader.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
			t.Errorf("%s: %v", query, err)
		}
		return n
	}
	seen := &[]answerSight{}
	b.cloudJobs = &cloudJobs{clock: clock, publish: func(topic string, payload []byte) error {
		*seen = append(*seen, answerSight{
			topic: topic, payload: string(payload), radio: radio(),
			stored:        count("SELECT count(*) FROM command_ack_outbox WHERE payload_json=?", string(payload)),
			ledger:        count("SELECT count(*) FROM applied_commands WHERE command_id=?", command),
			logged:        count("SELECT count(*) FROM actuator_log WHERE deveui=?", dispatchDevice),
			accepted:      count(fmt.Sprintf(acceptedRows, "="), command, reply),
			otherAccepted: count(fmt.Sprintf(acceptedRows, "<>"), command, reply),
		})
		return nil
	}}
	return seen
}

// checkAnswered holds the order the design relies on for an accepted
// delivery: every answer is published only after the command's ACCEPTED
// transport record holding the stand-in's reply id is committed (so after
// ChirpStack replied), each ACK only once the ledger row and the ACK row it
// publishes are committed, and the status only once the actuator log row is
// committed.
func checkAnswered(t *testing.T, seen []answerSight, wantStatus bool) {
	t.Helper()
	statuses := 0
	for i, s := range seen {
		s.log(t, i)
		if s.radio < 1 {
			t.Errorf("publish %d %s before the radio call: %+v", i, s.topic, s)
		}
		if s.accepted < 1 || s.otherAccepted != 0 {
			t.Errorf("publish %d %s before the accepted reply was committed: %+v", i, s.topic, s)
		}
		switch {
		case strings.HasSuffix(s.topic, "/command_ack"):
			if s.stored < 1 || s.ledger < 1 {
				t.Errorf("ACK %d published before its rows were committed: %+v", i, s)
			}
		case strings.HasSuffix(s.topic, "/status"):
			statuses++
			if s.logged < 1 {
				t.Errorf("status %d published before the actuator log row was committed: %+v", i, s)
			}
		default:
			t.Errorf("publish %d on %s", i, s.topic)
		}
	}
	if len(seen) == 0 || (statuses > 0) != wantStatus {
		t.Errorf("answers %+v", seen)
	}
}

// The polled STREGA paths answer in the order 0.9's flows answer: the ACK
// queue commits the ledger and the ACK row before the ACK is handed to the
// cloud, a success is answered only after ChirpStack accepted the frame,
// and the status follows the committed actuator log row (item 8e, rule 3:
// orderings the 0.9 recordings cannot show are pinned here).
func TestPolledStregaAnswerOrder(t *testing.T) {
	// Each accepted path gets its own stand-in reply id, so a committed
	// record holding it can only come from this delivery's reply.
	t.Run("settings interval", func(t *testing.T) {
		r := newSettingsRig(t)
		const reply = "5e771e05-0590-4590-8590-000000000590"
		radio := startStandInRadio(t, reply)
		seen := watchAnswers(t, r.b, r.commandClock, radio.calls, "590", reply)
		r.dispatchFresh(settingsItem(590, stregaIntervalKind, `"closedIntervalMinutes":30`))
		if radio.calls() != 1 || len(*seen) != 3 {
			t.Fatalf("radio %d, answers %+v", radio.calls(), *seen)
		}
		checkAnswered(t, *seen, true)
	})
	t.Run("cloud timed open", func(t *testing.T) {
		r := newSettingsRig(t)
		const reply = "c10d71ed-0591-4591-8591-000000000591"
		radio := startStandInRadio(t, reply)
		seen := watchAnswers(t, r.b, r.commandClock, radio.calls, "591", reply)
		r.dispatchFresh(settingsItem(591, "SET_STREGA_TIMED_ACTION", `"action":"OPEN","duration_seconds":120,"actor_user_uuid":"`+grantAdmin+`"`))
		if radio.calls() != 1 || len(*seen) != 3 {
			t.Fatalf("radio %d, answers %+v", radio.calls(), *seen)
		}
		checkAnswered(t, *seen, true)
	})
	t.Run("valve command", func(t *testing.T) {
		h, _, _ := freshValveRig(t)
		const reply = "7a17e0c0-0009-4009-8009-000000000009"
		radio := startStandInRadio(t, reply)
		seen := watchAnswers(t, h.b, h.commandClock, radio.calls, "9", reply)
		h.dispatchFresh(actorInput)
		if radio.calls() != 1 || len(*seen) != 3 {
			t.Fatalf("radio %d, answers %+v", radio.calls(), *seen)
		}
		checkAnswered(t, *seen, true)
	})
	// A frame ChirpStack refuses is never answered as applied: no SUCCESS or
	// APPLIED answer, no status and no ACCEPTED record, and the refusal ACK
	// is committed first.
	t.Run("radio refusal", func(t *testing.T) {
		r := newSettingsRig(t)
		refused := startStandInRadio(t, "")
		seen := watchAnswers(t, r.b, r.commandClock, refused.calls, "592", "")
		r.dispatchFresh(settingsItem(592, stregaIntervalKind, `"closedIntervalMinutes":30`))
		if refused.calls() != 1 || len(*seen) == 0 {
			t.Fatalf("radio %d, answers %+v", refused.calls(), *seen)
		}
		for i, s := range *seen {
			s.log(t, i)
			if !strings.HasSuffix(s.topic, "/command_ack") || strings.Contains(s.payload, `"SUCCESS"`) || strings.Contains(s.payload, `"APPLIED"`) {
				t.Errorf("answer %d after a refused frame: %+v", i, s)
			}
			if s.stored < 1 {
				t.Errorf("refusal %d published before its ACK row was committed: %+v", i, s)
			}
			if s.accepted+s.otherAccepted != 0 {
				t.Errorf("refusal %d with an ACCEPTED record: %+v", i, s)
			}
		}
		r.check("SELECT count(*) FROM actuator_log", "0")
	})
}

// dispatchFresh runs one stock poll of raw through the settings rig.
func (r *settingsRig) dispatchFresh(raw string) {
	r.t.Helper()
	poll := r.poll(cycleAnswer(200, "["+raw+"]"))
	if poll.peer.gateway == "" {
		r.t.Fatal("unverified poll")
	}
	if err := r.b.dispatchPolled(r.t.Context(), poll, r.commandClock); err != nil {
		r.t.Fatal(err)
	}
}

type standInRadio struct{ loopbackRadio }

func (l *standInRadio) calls() int { return l.sent() }

// startStandInRadio answers every enqueue with the queue id reply, or with
// InvalidArgument when reply is empty, and points the backend's ChirpStack
// address at it.
func startStandInRadio(t *testing.T, reply string) *standInRadio {
	t.Helper()
	l := &standInRadio{}
	radio := &testValveRadio{enqueue: func(_ context.Context, request *api.EnqueueDeviceQueueItemRequest) (*api.EnqueueDeviceQueueItemResponse, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		item := request.GetQueueItem()
		l.frames = append(l.frames, append([]byte{byte(item.GetFPort())}, item.GetData()...))
		if reply == "" {
			return nil, status.Error(codes.InvalidArgument, "synthetic refusal")
		}
		return &api.EnqueueDeviceQueueItemResponse{Id: reply}, nil
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api.RegisterDeviceServiceServer(server, radio)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	t.Setenv("CHIRPSTACK_API_URL", "http://"+listener.Addr().String())
	return l
}
