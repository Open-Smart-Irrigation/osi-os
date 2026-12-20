package main

import "testing"

func TestSyncBoundMissingExpectationTable(t *testing.T) {
	for text, want := range map[string]bool{
		"SQL logic error: no such table: valve_actuation_expectations (1)": true,
		"NO SUCH TABLE:  VALVE_ACTUATION_EXPECTATIONS":                     true,
		"no such table: valve_actuation_expectations_archive":              false,
		"no such table: applied_commands":                                  false,
		"no such column: valve_actuation_expectations":                     false,
	} {
		if missingExpectationTable.MatchString(text) != want {
			t.Fatal(text)
		}
	}
}
