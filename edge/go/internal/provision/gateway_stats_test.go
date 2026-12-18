package provision

import (
	"context"
	"slices"
	"testing"
)

func TestFreshGatewayStatsInterval(t *testing.T) {
	f := newFreshFixture(t)
	r := &freshRun{req: f.req}
	const tenantID = "11111111-1111-4111-8111-111111111111"
	if err := r.gateway(context.Background(), tenantID); err != nil {
		t.Fatalf("create gateway: %v", err)
	}
	g := f.gateway()
	if g.GetStatsInterval() != 30 {
		t.Errorf("created stats_interval = %d, want 30 seconds", g.GetStatsInterval())
	}
	if got, want := f.world.calls, []string{rpcG + "Get", rpcG + "Create", rpcG + "Get"}; !slices.Equal(got, want) {
		t.Errorf("create calls = %v, want %v", got, want)
	}
	// Reuse is read-only even if an existing gateway uses another cadence.
	g.StatsInterval = 60
	f.world.resetCalls()
	if err := r.gateway(context.Background(), tenantID); err != nil {
		t.Fatalf("reuse gateway: %v", err)
	}
	if got, want := f.world.calls, []string{rpcG + "Get"}; !slices.Equal(got, want) {
		t.Errorf("reuse calls = %v, want %v", got, want)
	}
	if g.GetStatsInterval() != 60 {
		t.Errorf("existing stats_interval = %d, want 60 seconds unchanged", g.GetStatsInterval())
	}
}
