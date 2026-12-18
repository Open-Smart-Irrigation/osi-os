// Package farmboot checks a farm database against an independently supplied
// reference before anything opens it for writing.
package farmboot

import (
	"errors"
	"osi-edge/internal/jsvalue"
	"strings"
	"unicode/utf8"
)

// This file is a port of lib/osi-migrate/sql-normalize.js (normalizeSqlClause)
// and the v3 pieces of lib/osi-migrate/fingerprints.js (stripSqlComments,
// canonicalizeGatewayEuiCoalesce, normalizeSqlV3). Every rule is the
// JavaScript's, including its quirks. All the delimiters the rules look at
// are ASCII, so working on UTF-8 bytes equals working on UTF-16 units.
//
// Keep the pinned catalog restriction on non-ASCII text outside literals
// and comments. Expanding that domain needs independent parity vectors.

// ErrNonASCII is returned when a non-ASCII character outside a string literal
// and a comment would have to be lower-cased.
var ErrNonASCII = errors.New("farmboot: non-ASCII character outside a literal")

// jsSpace is ECMAScript's \s.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00a0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

func isPunct(b byte) bool {
	switch b {
	case '(', ')', ',', ';', '=', '<', '>', '+', '-', '*', '/', '|', '.':
		return true
	}
	return false
}

// NormalizeSQLClause folds whitespace, identifier quoting and case as
// normalizeSqlClause does, leaving single-quoted literals untouched.
func NormalizeSQLClause(src string) (string, error) {
	var out strings.Builder
	var last byte
	has, pending, nonASCII := false, false, false
	emit := func(piece string, lower bool) {
		if piece == "" {
			return
		}
		if pending {
			if has && !isPunct(last) && !isPunct(piece[0]) {
				out.WriteByte(' ')
			}
			pending = false
		}
		if lower {
			for i := 0; i < len(piece); i++ {
				if piece[i] >= utf8.RuneSelf {
					nonASCII = true
					break
				}
			}
			piece = jsvalue.Lower(piece)
		}
		out.WriteString(piece)
		last, has = piece[len(piece)-1], true
	}
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == '\'' {
			j := i + 1
			for j < len(src) {
				if src[j] == '\'' {
					if j+1 < len(src) && src[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			emit(src[i:j], false)
			i = j
			continue
		}
		if ch == '"' || ch == '`' {
			j := i + 1
			var ident strings.Builder
			for j < len(src) {
				if src[j] == ch {
					if j+1 < len(src) && src[j+1] == ch {
						ident.WriteByte(ch)
						j += 2
						continue
					}
					j++
					break
				}
				ident.WriteByte(src[j])
				j++
			}
			emit(ident.String(), true)
			i = j
			continue
		}
		if ch == '[' {
			if end := strings.IndexByte(src[i+1:], ']'); end != -1 {
				emit(src[i+1:i+1+end], true)
				i += end + 2
				continue
			}
		}
		r, size := rune(ch), 1
		if ch >= utf8.RuneSelf {
			r, size = utf8.DecodeRuneInString(src[i:])
		}
		if jsSpace(r) {
			pending = true
			i += size
			continue
		}
		emit(src[i:i+size], true)
		i += size
	}
	if nonASCII {
		return "", ErrNonASCII
	}
	return out.String(), nil
}

// StripSQLComments removes -- and /* */ comments outside quoted text and
// bracketed identifiers, replacing each with one space.
func StripSQLComments(src string) string {
	var out strings.Builder
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == '\'' || ch == '"' || ch == '`' {
			j := i + 1
			for j < len(src) {
				if src[j] == ch {
					if j+1 < len(src) && src[j+1] == ch {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			out.WriteString(src[i:j])
			i = j
			continue
		}
		if ch == '[' {
			if end := strings.IndexByte(src[i+1:], ']'); end != -1 {
				out.WriteString(src[i : i+1+end+1])
				i += end + 2
				continue
			}
		}
		if ch == '-' && i+1 < len(src) && src[i+1] == '-' {
			j := i + 2
			for j < len(src) && src[j] != '\n' {
				j++
			}
			out.WriteByte(' ')
			i = j
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			j := len(src)
			if end := strings.Index(src[i+2:], "*/"); end != -1 {
				j = i + 2 + end + 2
			}
			out.WriteByte(' ')
			i = j
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

// trailingEUIArgument finds the JavaScript regex (^|,)(null|'<16 hex>')$ at
// the end of s and returns the index where its match starts and where the
// argument itself starts.
func trailingEUIArgument(s string) (matchStart, argStart int, ok bool) {
	var arg int
	switch {
	case len(s) >= 4 && jsvalue.Lower(s[len(s)-4:]) == "null":
		arg = len(s) - 4
	case len(s) >= 18 && s[len(s)-18] == '\'' && s[len(s)-1] == '\'' && isHex16(s[len(s)-17:len(s)-1]):
		arg = len(s) - 18
	default:
		return 0, 0, false
	}
	if arg == 0 {
		return 0, 0, true
	}
	if s[arg-1] == ',' {
		return arg - 1, arg, true
	}
	return 0, 0, false
}

func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// CanonicalizeGatewayEuiCoalesce rewrites the trailing null or 16-hex
// argument of a coalesce(...) call that mentions gateway_device_eui to
// '<gateway_eui>', recursively, and touches nothing else. It is the
// JavaScript's scan, including its handling of an unterminated call.
func CanonicalizeGatewayEuiCoalesce(text string) string {
	var out strings.Builder
	i := 0
	for i < len(text) {
		idx := strings.Index(text[i:], "coalesce(")
		if idx == -1 {
			out.WriteString(text[i:])
			break
		}
		idx += i
		out.WriteString(text[i:idx])
		open := idx + len("coalesce")
		depth, j := 0, open
		for ; j < len(text); j++ {
			if text[j] == '(' {
				depth++
			} else if text[j] == ')' {
				depth--
				if depth == 0 {
					j++
					break
				}
			}
		}
		inner := ""
		if j-1 > open+1 {
			inner = text[open+1 : j-1]
		}
		inner = CanonicalizeGatewayEuiCoalesce(inner)
		if strings.Contains(inner, "gateway_device_eui") {
			if matchStart, argStart, ok := trailingEUIArgument(inner); ok {
				inner = inner[:matchStart] + inner[matchStart:argStart] + "'<gateway_eui>'"
			}
		}
		out.WriteString("coalesce(" + inner + ")")
		i = j
	}
	return out.String()
}

// NormalizeSQLV3 is the current fingerprint normalizer: comments out, clause
// normalization, then the gateway-EUI coalesce canonicalization.
func NormalizeSQLV3(sql string) (string, error) {
	text, err := NormalizeSQLClause(StripSQLComments(sql))
	if err != nil {
		return "", err
	}
	return CanonicalizeGatewayEuiCoalesce(text), nil
}
