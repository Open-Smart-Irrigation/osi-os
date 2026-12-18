package main

import (
	"strings"
	"testing"
)

// A client can edit both revision streams while a gateway position is updated.
// Retrying an old success must neither move a head nor enqueue a second event.
func TestNetworkWriteIndependentRevisions(t *testing.T) {
	t.Setenv("DEVICE_EUI", networkWriteGateway)
	f := newNetworkWriteTest(t, "1")
	request := func(method, path, body string, want int) map[string]any {
		t.Helper()
		user := "alice"
		if path == "/api/gateway/location" {
			user = "admin"
		}
		return f.object(f.want(user, method, path, body, want, ""))
	}
	const (
		location = "/api/devices/A840410000000001/installation-location"
		radio    = "/api/devices/A840410000000001/radio-configuration"
		gateway  = "/api/gateway/location"
		first    = `{"revisionUuid":"33333333-3333-4333-8333-333333333333","values":{"latitude":46,"longitude":7,"effectiveFrom":"2026-01-01T00:00:00.000Z"}}`
		config   = `{"revisionUuid":"66666666-6666-4666-8666-666666666666","values":{"txPowerDbm":14,"antennaGainDbi":3,"effectiveFrom":"2026-01-01T00:00:00.000Z"}}`
		next     = `{"revisionUuid":"55555555-5555-4555-8555-555555555555","baseRevisionUuid":"33333333-3333-4333-8333-333333333333","values":{"latitude":46.5,"longitude":7,"effectiveFrom":"2026-02-01T00:00:00.000Z"}}`
	)
	request("PUT", location, first, 201)
	request("PUT", radio, config, 201)
	request("PUT", gateway, `{"latitude":47,"longitude":8}`, 200)
	request("PUT", location, strings.Replace(next, "33333333-3333-4333-8333-333333333333", "66666666-6666-4666-8666-666666666666", 1), 409)
	request("PUT", location, next, 201)
	request("PUT", location, first, 200)
	request("PUT", radio, config, 200)
	if got := request("GET", location, "", 200); got["revisionNo"] != 2.0 || got["latitude"] != 46.5 {
		t.Fatalf("location head: %v", got)
	}
	if got := request("GET", radio, "", 200); got["revisionNo"] != 1.0 || got["tx_power_dbm"] != 14.0 {
		t.Fatalf("radio head: %v", got)
	}
	if got := request("GET", gateway, "", 200); got["latitude"] != 47.0 || got["source"] != "static" {
		t.Fatalf("gateway: %v", got)
	}
	var locations, configs int
	err := f.db.QueryRowContext(t.Context(), `SELECT count(*) FILTER (WHERE op='DEVICE_INSTALLATION_LOCATION_REVISED'),
 count(*) FILTER (WHERE op='DEVICE_RADIO_CONFIGURATION_REVISED') FROM sync_outbox`).Scan(&locations, &configs)
	if err != nil || locations != 2 || configs != 1 {
		t.Fatalf("revision events: locations=%d radio=%d err=%v", locations, configs, err)
	}
}
