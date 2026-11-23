// Package jsvalue models the JSON values used by the JavaScript wire contract.
package jsvalue

import (
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf16"
)

type Kind uint8

const (
	Undefined Kind = iota
	Null
	Boolean
	Number
	String
	Array
	Object
)

// Value distinguishes absent fields, nulls and strings containing lone UTF-16
// surrogates. Object properties retain their creation order.
type Value struct {
	Kind   Kind
	Bool   bool
	Num    float64
	Text   []uint16
	List   []Value
	Fields []Field
}

type Field struct {
	Key   []uint16
	Value Value
}

func Property(key string, value Value) Field {
	return Field{Key: utf16.Encode([]rune(key)), Value: value}
}

func Str(s string) Value   { return Value{Kind: String, Text: utf16.Encode([]rune(s))} }
func Num(n float64) Value  { return Value{Kind: Number, Num: n} }
func Bool(b bool) Value    { return Value{Kind: Boolean, Bool: b} }
func Obj(f ...Field) Value { return Value{Kind: Object, Fields: f} }
func Arr(v ...Value) Value { return Value{Kind: Array, List: v} }
func Nil() Value           { return Value{Kind: Null} }

func (v Value) Get(key string) Value {
	for i := len(v.Fields) - 1; i >= 0; i-- {
		if string(utf16.Decode(v.Fields[i].Key)) == key {
			return v.Fields[i].Value
		}
	}
	return Value{}
}

func (v Value) Truthy() bool {
	switch v.Kind {
	case Undefined, Null:
		return false
	case Boolean:
		return v.Bool
	case Number:
		return v.Num != 0 && !math.IsNaN(v.Num)
	case String:
		return len(v.Text) != 0
	default:
		return true
	}
}

func (v Value) ToString() string {
	switch v.Kind {
	case Undefined:
		return "undefined"
	case Null:
		return "null"
	case Boolean:
		return strconv.FormatBool(v.Bool)
	case Number:
		if math.IsInf(v.Num, 1) {
			return "Infinity"
		}
		if math.IsInf(v.Num, -1) {
			return "-Infinity"
		}
		return string(appendNumber(nil, v.Num))
	case String:
		return string(utf16.Decode(v.Text))
	case Array:
		parts := make([]string, len(v.List))
		for i, member := range v.List {
			if member.Kind != Undefined && member.Kind != Null {
				parts[i] = member.ToString()
			}
		}
		return strings.Join(parts, ",")
	default:
		return "[object Object]"
	}
}

// PrimitiveConversionError is V8's message for a failed JSON value conversion.
const PrimitiveConversionError = "Cannot convert object to primitive value"

// StringThrows reports whether JavaScript String(v) throws a TypeError. A
// parsed object with an own "toString" key shadows Object.prototype.toString
// with a non-callable value, ToPrimitive then falls through to valueOf, which
// returns the object itself, so the conversion fails. Arrays join their
// elements, so the same applies to any element.
func (v Value) StringThrows() bool {
	switch v.Kind {
	case Object:
		for _, f := range v.Fields {
			if string(utf16.Decode(f.Key)) == "toString" {
				return true
			}
		}
	case Array:
		for _, member := range v.List {
			if member.StringThrows() {
				return true
			}
		}
	}
	return false
}

func (v Value) OrEmpty() Value {
	if !v.Truthy() {
		return Str("")
	}
	return v
}

func (v Value) ToNumber() float64 {
	switch v.Kind {
	case Null:
		return 0
	case Boolean:
		if v.Bool {
			return 1
		}
		return 0
	case Number:
		return v.Num
	case String, Array:
		s := Trim(v.ToString())
		switch s {
		case "":
			return 0
		case "Infinity", "+Infinity":
			return math.Inf(1)
		case "-Infinity":
			return math.Inf(-1)
		}
		if len(s) > 2 && s[0] == '0' && strings.ContainsRune("xXoObB", rune(s[1])) {
			if strings.ContainsRune(s, '_') {
				return math.NaN()
			}
			n, err := strconv.ParseUint(s, 0, 64)
			if err == nil {
				return float64(n)
			}
			if errors.Is(err, strconv.ErrRange) {
				if integer, ok := new(big.Int).SetString(s, 0); ok {
					n, _ := integer.Float64()
					return n
				}
			}
			return math.NaN()
		}
		if strings.ContainsAny(s, "_xXpPiInN") {
			return math.NaN()
		}
		n, err := strconv.ParseFloat(s, 64)
		if err == nil || math.IsInf(n, 0) {
			return n
		}
	}
	return math.NaN()
}

// Trim implements ECMAScript's WhiteSpace and LineTerminator sets.
func Trim(s string) string { return strings.TrimFunc(s, jsSpace) }

func (v Value) TrimmedString() Value {
	if v.Kind != String {
		return Str(Trim(v.ToString()))
	}
	start, end := 0, len(v.Text)
	for start < end && jsSpace(rune(v.Text[start])) {
		start++
	}
	for start < end && jsSpace(rune(v.Text[end-1])) {
		end--
	}
	return Value{Kind: String, Text: v.Text[start:end]}
}

func jsSpace(r rune) bool {
	return r >= 0x2000 && r <= 0x200a ||
		strings.ContainsRune("\t\n\v\f\r \u00a0\u1680\u2028\u2029\u202f\u205f\u3000\ufeff", r)
}

// UTF8 returns the equivalent of Node's Buffer.from(string). Bcryptjs uses
// the three-byte encoding of a lone surrogate instead of substituting U+FFFD.
func (v Value) UTF8(bcrypt bool) []byte {
	out := make([]byte, 0, len(v.Text))
	for i := 0; i < len(v.Text); i++ {
		r := rune(v.Text[i])
		if utf16.IsSurrogate(r) {
			if i+1 < len(v.Text) {
				if pair := utf16.DecodeRune(r, rune(v.Text[i+1])); pair != '\ufffd' {
					out = appendRune(out, pair)
					i++
					continue
				}
			}
			if !bcrypt {
				r = '\ufffd'
			}
		}
		out = appendRune(out, r)
	}
	return out
}
