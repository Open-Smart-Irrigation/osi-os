package main

import "osi-edge/internal/jsvalue"

// historyWorkspaceRow is one SELECT * row by column name, each value with
// its storage class as node-sqlite3 hands it over. A column the table lacks
// is absent, which reads as undefined.
type historyWorkspaceRow map[string]historyColumn

type historyColumn struct {
	value   storedValue
	present bool
}

func (row historyWorkspaceRow) column(name string) historyColumn {
	if column, ok := row[name]; ok {
		return column
	}
	return historyColumn{}
}

// passthrough serializes in place; an absent column is undefined, which
// JSON.stringify omits.
func (column historyColumn) passthrough() jsvalue.Value {
	if !column.present {
		return jsvalue.Value{}
	}
	return column.value.json()
}

// isDefault is boolValue(row.is_default, false): only 1, '1' and 'true' are true.
func (column historyColumn) isDefault() bool {
	if column.value.is("1") || column.value.is("true") {
		return true
	}
	switch raw := column.value.raw.(type) {
	case int64:
		return raw == 1
	case float64:
		return raw == 1
	}
	return false
}
