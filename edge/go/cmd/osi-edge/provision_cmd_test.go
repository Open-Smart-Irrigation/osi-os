package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// dispatchCalls counts which handler dispatch started. Every handler is a
// fake: no test starts the runtime, reads the environment file or opens a DB.
type dispatchCalls struct {
	runtime, tls, provision int
}

func (c *dispatchCalls) handlers(runtimeCode, tlsCode, provisionCode int) dispatchHandlers {
	return dispatchHandlers{
		runtime:   func() int { c.runtime++; return runtimeCode },
		tls:       func() int { c.tls++; return tlsCode },
		provision: func() int { c.provision++; return provisionCode },
	}
}

func TestDispatchTopLevelAndTLSCheck(t *testing.T) {
	t.Run("no arguments starts the runtime", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		if code := dispatch(nil, &errOut, calls.handlers(7, 8, 9)); code != 7 {
			t.Fatalf("exit = %d, want the runtime's 7", code)
		}
		if calls != (dispatchCalls{runtime: 1}) {
			t.Fatalf("calls = %+v, want only the runtime", calls)
		}
	})
	t.Run("exact tls-check runs the TLS check", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		if code := dispatch([]string{"tls-check"}, &errOut, calls.handlers(7, 8, 9)); code != 8 {
			t.Fatalf("exit = %d, want the TLS check's 8", code)
		}
		if calls != (dispatchCalls{tls: 1}) {
			t.Fatalf("calls = %+v, want only the TLS check", calls)
		}
	})
	for _, args := range [][]string{
		{"tls-check", "extra-ARGV-CANARY"},
		{"serve-ARGV-CANARY"},
		{"--help"},
		{"TLS-CHECK"},
		{""},
	} {
		t.Run("usage for "+fmt.Sprint(len(args))+" args "+strings.Join(args, ","), func(t *testing.T) {
			var calls dispatchCalls
			var errOut bytes.Buffer
			if code := dispatch(args, &errOut, calls.handlers(7, 8, 9)); code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if calls != (dispatchCalls{}) {
				t.Fatalf("calls = %+v, want none", calls)
			}
			if !strings.Contains(errOut.String(), "usage:") || strings.Contains(errOut.String(), "ARGV-CANARY") {
				t.Fatalf("stderr = %q, want usage without the arguments", errOut.String())
			}
		})
	}
}

func TestDispatchProvisionArgsFailBeforeRuntime(t *testing.T) {
	usage := [][]string{
		{"provision"},
		{"provision", "bogus-ARGV-CANARY"},
		{"provision", ""},
		{"provision", "import-key-only", "extra-ARGV-CANARY"},
		{"provision", "fresh", "extra-ARGV-CANARY"},
		{"provision", "import-key-only", "fresh"},
		{"Provision", "import-key-only"},
	}
	for _, args := range usage {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var calls dispatchCalls
			var errOut bytes.Buffer
			if code := dispatch(args, &errOut, calls.handlers(7, 8, 9)); code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if calls != (dispatchCalls{}) {
				t.Fatalf("calls = %+v, want none", calls)
			}
			if strings.Contains(errOut.String(), "ARGV-CANARY") {
				t.Fatalf("stderr echoes an argument: %q", errOut.String())
			}
		})
	}
	t.Run("provision fresh is unsupported", func(t *testing.T) {
		var calls dispatchCalls
		var errOut bytes.Buffer
		if code := dispatch([]string{"provision", "fresh"}, &errOut, calls.handlers(7, 8, 9)); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if calls != (dispatchCalls{}) {
			t.Fatalf("calls = %+v, want none", calls)
		}
		if !strings.Contains(errOut.String(), "not supported") {
			t.Fatalf("stderr = %q, want an unsupported message", errOut.String())
		}
	})
}
