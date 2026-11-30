package syncoutbox

import (
	"errors"
	"os"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func TestPinnedOutboxMark(t *testing.T) {
	raw, err := os.ReadFile("testdata/mark.json")
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := jsvalue.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if fixture.Get("oracle").MustString() != "7f6fd15b9257faf396e1a50ef006e90b20a284d3" ||
		len(fixture.Get("cases").List) < 25 {
		t.Fatal("missing pinned vectors")
	}
	markAt := fixtureTime(t, fixture, "markAt")
	failAt := fixtureTime(t, fixture, "failAt")
	for _, row := range fixture.Get("cases").List {
		t.Run(row.Get("name").MustString(), func(t *testing.T) {
			msg := row.Get("msg")
			plan, err := Classify(msg.Get("statusCode"), msg.Get("_syncEventIds"), msg.Get("payload"), !isFalse(row.Get("rejectionPolicy")))
			expected := row.Get("expected")
			if wantErr := expected.Get("error"); wantErr.Kind == jsvalue.String {
				if err == nil || err.Error() != wantErr.MustString() {
					t.Fatalf("classification error = %v, want %v", err, wantErr.MustString())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			prior := row.Get("prior")
			if prior.Kind == jsvalue.Undefined {
				prior = fixture.Get("outboxError")
			}
			outcome, at := MarksSucceeded, markAt
			completed := expected
			marks := expected.Get("marks").List
			switch {
			case isFalse(row.Get("peerAccepted")):
				outcome = PeerStale
				completed = row.Get("completed")
				if len(marks) != 0 {
					t.Fatal("oracle marked a stale response")
				}
			case row.Get("failMark").Kind == jsvalue.Number:
				outcome, at = MarkFailed, failAt
				completed = row.Get("completed")
				failIndex := int(row.Get("failMark").Num)
				if len(marks) != failIndex {
					t.Fatal("oracle did not stop at the failed mark")
				}
				wantPrefix := completed.Get("marks").List[:failIndex]
				assertJSON(t, jsvalue.Arr(marks...), jsvalue.Arr(wantPrefix...))
			}
			assertJSON(t, planMarks(plan, fixture.Get("markAt")), completed.Get("marks"))
			var markErr error
			if outcome == MarkFailed {
				message := "synthetic SQLite mark failure"
				if value := row.Get("markError"); value.Kind == jsvalue.String {
					message = value.MustString()
				}
				markErr = errors.New(message)
			}
			if plan.Phase == RequiresMarks {
				assertJSON(t, patchList(plan.Complete(AwaitingMarks, prior, markAt, nil)), jsvalue.Arr())
			}
			if updated := row.Get("priorDuringMarks"); updated.Kind == jsvalue.Object {
				prior = updated
			}
			assertJSON(t, patchList(plan.Complete(outcome, prior, at, markErr)), expected.Get("patches"))
		})
	}
}

func isFalse(value jsvalue.Value) bool {
	return value.Kind == jsvalue.Boolean && !value.Bool
}

func fixtureTime(t *testing.T, fixture jsvalue.Value, key string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, fixture.Get(key).MustString())
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func planMarks(plan Plan, at jsvalue.Value) jsvalue.Value {
	var marks []jsvalue.Value
	mark := func(kind string, ids ...jsvalue.Value) []jsvalue.Field {
		return []jsvalue.Field{
			jsvalue.Property("kind", jsvalue.Str(kind)), jsvalue.Property("at", at),
			jsvalue.Property("ids", jsvalue.Arr(ids...)),
		}
	}
	if len(plan.Delivered) != 0 {
		marks = append(marks, jsvalue.Obj(mark("delivered", plan.Delivered...)...))
	}
	for _, rejection := range plan.Rejected {
		marks = append(marks, jsvalue.Obj(append(mark("rejected", rejection.ID),
			jsvalue.Property("reason", rejection.Reason),
			jsvalue.Property("code", jsvalue.Str(rejection.Code)),
			jsvalue.Property("rejectionClass", jsvalue.Str(rejection.Class)),
		)...))
	}
	if len(plan.Retryable) != 0 {
		marks = append(marks, jsvalue.Obj(mark("retry", plan.Retryable...)...))
	}
	return jsvalue.Arr(marks...)
}

func patchList(patch jsvalue.Value) jsvalue.Value {
	if patch.Kind == jsvalue.Undefined {
		return jsvalue.Arr()
	}
	return jsvalue.Arr(patch)
}

func assertJSON(t *testing.T, actual, expected jsvalue.Value) {
	t.Helper()
	got, err := jsvalue.Stringify(actual)
	if err != nil {
		t.Fatal(err)
	}
	want, err := jsvalue.Stringify(expected)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}
