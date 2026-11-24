package main

import "math"

// Column values scanned into any keep their SQLite storage class
// (modernc: TEXT string, BLOB []byte, INTEGER int64, REAL float64, NULL nil),
// which node-sqlite3 maps to string, Buffer, number and null.

// storedText is the value when it is a JavaScript string (TEXT).
func storedText(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// storedTruthy is JavaScript truthiness of the value node-sqlite3 returns.
// A Buffer is an object, so a BLOB is truthy even when it is empty.
func storedTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case int64:
		return v != 0
	case float64:
		return v != 0 && !math.IsNaN(v)
	case string:
		return v != ""
	case bool:
		return v
	}
	return true
}
