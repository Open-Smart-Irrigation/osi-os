package main

import (
	"math"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

// Shared request-value rules of the Journal resource writes (plot, plot group,
// custom vocabulary). Role, body limit and identity-key checks run before these
// writers are called, inside the caller's single immediate transaction.

// jwrAbsent is `value == null`.
func jwrAbsent(value jsvalue.Value) bool {
	return value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null
}

// jwrArg binds a value the way node-sqlite3 binds it.
func jwrArg(value jsvalue.Value) any { return storedOfJS(value).arg() }

// jwrIs is `value === literal`.
func jwrIs(value jsvalue.Value, literal string) bool {
	return value.Kind == jsvalue.String && value.MustString() == literal
}

// jwrSame is `a === b` between stored or normalized scalar values.
func jwrSame(a, b jsvalue.Value) bool { return storedStrictEqual(storedOfJS(a), storedOfJS(b)) }

func jwrField(name string) jsvalue.Value {
	return jsvalue.Obj(jsvalue.Property("field", jsvalue.Str(name)))
}

// jwrText is boundedText: Null or the (trimmed) string. An empty optional
// string becomes Null.
func jwrText(value jsvalue.Value, field string, required bool, maxBytes int) (jsvalue.Value, error) {
	if jwrAbsent(value) {
		if required {
			return jsvalue.Value{}, jwError(422, "required", field+" is required", jwrField(field))
		}
		return jsvalue.Nil(), nil
	}
	if value.Kind != jsvalue.String {
		return jsvalue.Value{}, jwError(422, "invalid_type", field+" must be text", jwrField(field))
	}
	text := value.TrimmedString()
	if required && len(text.Text) == 0 {
		return jsvalue.Value{}, jwError(422, "required", field+" is required", jwrField(field))
	}
	if len(text.UTF8(false)) > maxBytes {
		return jsvalue.Value{}, jwError(413, "text_too_large", field+" exceeds its byte limit", jsvalue.Obj(
			jsvalue.Property("field", jsvalue.Str(field)),
			jsvalue.Property("max_bytes", jsvalue.Num(float64(maxBytes))),
		))
	}
	if len(text.Text) == 0 {
		return jsvalue.Nil(), nil
	}
	return text, nil
}

func jwrInteger(n float64) bool { return !math.IsInf(n, 0) && !math.IsNaN(n) && n == math.Trunc(n) }

// jwrBaseVersion is exactBaseVersion.
func jwrBaseVersion(value jsvalue.Value, creating bool) error {
	if value.Kind == jsvalue.Number && jwrInteger(value.Num) && value.Num >= 0 && (!creating || value.Num == 0) {
		return nil
	}
	message := "base_sync_version must match the current resource version"
	if creating {
		message = "New resources require base_sync_version 0"
	}
	return jwError(409, "stale_version", message)
}

// jwrFlag is `value == null ? 1 : Number(value)` restricted to 0 and 1.
func jwrFlag(value jsvalue.Value) (float64, bool, error) {
	if jwrAbsent(value) {
		return 1, true, nil
	}
	n, err := value.CoerceNumber()
	if err != nil {
		return 0, false, err
	}
	return n, n == 0 || n == 1, nil
}

// jwrVersion is Number(row.sync_version).
func jwrVersion(row jsvalue.Value) float64 { return storedOfJS(row.Get("sync_version")).number() }

// jwrResourceIDs resolves the body and path identifiers of one resource.
func jwrResourceIDs(input jsvalue.Value, field, pathUUID, noun string) (string, error) {
	inputUUID, err := jwUUID(input.Get(field), field, pathUUID == "")
	if err != nil {
		return "", err
	}
	source := pathUUID
	if source == "" {
		source = inputUUID
	}
	id, err := jwUUID(jsvalue.Str(source), field, true)
	if err != nil {
		return "", err
	}
	if inputUUID != "" && inputUUID != id {
		return "", jwError(400, "path_body_mismatch", "Path and body "+noun+" UUID differ")
	}
	return id, nil
}

// jwrResponse appends the emission receipt to a resource response.
func jwrResponse(name string, resource jsvalue.Value, created bool, emission jsvalue.Value) jsvalue.Value {
	fields := []jsvalue.Field{
		jsvalue.Property(name, resource),
		jsvalue.Property("created", jsvalue.Bool(created)),
	}
	return jsvalue.Obj(append(fields, jwReceipt(emission).Fields...)...)
}

// jwrKey is a map key that keeps the string's code units apart.
func jwrKey(value jsvalue.Value) string { return string(utf16.Decode(value.Text)) }
