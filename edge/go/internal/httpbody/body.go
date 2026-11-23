// Package httpbody implements the Node-RED HTTP In body parser shared by the
// edge's routes. Transport errors are returned to the route dispatcher.
package httpbody

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"osi-edge/internal/jsvalue"
)

// Body carries req.body. Raw binary payloads use Buffer; all other payloads
// (including text and the absent body on GET and HEAD) use Value.
type Body struct {
	Value  jsvalue.Value
	Buffer []byte
}

const maxBody = 5 * 1024 * 1024

var (
	mediaTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)
	parameterPattern = regexp.MustCompile("; *([!#$%&'*+.^_`|~0-9A-Za-z-]+) *= *(\"(?:[\\x0b\\x20\\x21\\x23-\\x5b\\x5d-\\x7e\\x80-\\xff]|\\\\[\\x0b\\x20-\\xff])*\"|[!#$%&'*+.^_`|~0-9A-Za-z-]+) *")
)

func Parse(r *http.Request) (Body, error) {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return Body{}, nil
	}
	mediaType, charset, err := contentType(r.Header.Get("Content-Type"))
	if err != nil {
		return Body{}, err
	}
	stream := r.Body
	if stream == nil {
		stream = http.NoBody
	}
	hasBody := len(r.TransferEncoding) != 0 || r.ContentLength != 0 || r.Header.Get("Content-Length") != ""
	isForm := mediaType == "application/x-www-form-urlencoded"
	if !hasBody || (!isForm && mediaType != "application/json") {
		return parseRaw(stream, mediaType)
	}
	if isForm && charset != "utf-8" {
		return Body{}, errors.New("unsupported form charset")
	}
	data, err := readEncoded(stream, strings.Join(r.Header.Values("Content-Encoding"), ", "))
	if err != nil {
		return Body{}, err
	}
	if isForm {
		value, err := parseForm(string(decodeUTF8(data)))
		return Body{Value: value}, err
	}
	data, err = decodeJSONCharset(data, charset)
	if err != nil {
		return Body{}, err
	}
	if len(data) == 0 {
		return Body{Value: jsvalue.Obj()}, nil
	}
	value, err := jsvalue.Parse(data)
	if err == nil && value.Kind != jsvalue.Object && value.Kind != jsvalue.Array {
		err = errors.New("expected JSON object or array")
	}
	return Body{Value: value}, err
}

func latin1(raw string) string {
	runes := make([]rune, len(raw))
	for i := 0; i < len(raw); i++ {
		runes[i] = rune(raw[i])
	}
	return string(runes)
}

func contentType(header string) (string, string, error) {
	if header == "" {
		return "", "utf-8", nil
	}
	mediaType, remainder, hasParameters := strings.Cut(header, ";")
	mediaType = strings.ToLower(jsvalue.Trim(mediaType))
	if !mediaTypePattern.MatchString(mediaType) {
		return "", "", errors.New("invalid Content-Type")
	}

	charset := "utf-8"
	if hasParameters {
		// Node passes header bytes to content-type as latin1 code units, so
		// match the pattern over one rune per byte, not over UTF-8.
		parameters := ";" + latin1(remainder)
		end := 0
		for _, match := range parameterPattern.FindAllStringSubmatchIndex(parameters, -1) {
			if match[0] != end {
				break
			}
			end = match[1]
			if strings.EqualFold(parameters[match[2]:match[3]], "charset") {
				charset = strings.ToLower(unquoteParameter(parameters[match[4]:match[5]]))
			}
		}
		if end != len(parameters) {
			return "", "", errors.New("invalid Content-Type parameters")
		}
	}
	if charset == "" {
		charset = "utf-8"
	}
	return mediaType, charset, nil
}

func unquoteParameter(value string) string {
	if value[0] != '"' {
		return value
	}
	value = value[1 : len(value)-1]
	var result strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' {
			i++
		}
		result.WriteByte(value[i])
	}
	return result.String()
}

func readEncoded(stream io.Reader, encoding string) ([]byte, error) {
	var inflated io.ReadCloser
	var err error
	switch strings.ToLower(encoding) {
	case "", "identity":
	case "gzip":
		return readGzip(stream)
	case "deflate":
		inflated, err = zlib.NewReader(stream)
	default:
		return nil, errors.New("unsupported Content-Encoding")
	}
	if err != nil {
		return nil, err
	}
	if inflated != nil {
		defer inflated.Close()
		stream = inflated
	}
	return readLimited(stream)
}

func readLimited(stream io.Reader) ([]byte, error) {
	var data bytes.Buffer
	if err := copyLimited(&data, stream); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func copyLimited(data *bytes.Buffer, stream io.Reader) error {
	_, err := data.ReadFrom(io.LimitReader(stream, int64(maxBody+1-data.Len())))
	if data.Len() > maxBody {
		return errors.New("request body exceeds Node-RED API limit")
	}
	return err
}

// Node zlib reads concatenated gzip members and stops at the first padding
// NUL after a completed member.
func readGzip(stream io.Reader) ([]byte, error) {
	compressed := bufio.NewReader(stream)
	member, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, err
	}
	defer member.Close()
	var data bytes.Buffer
	for {
		member.Multistream(false)
		if err := copyLimited(&data, member); err != nil {
			return nil, err
		}
		next, err := compressed.Peek(1)
		if errors.Is(err, io.EOF) || (err == nil && next[0] == 0) {
			return data.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
		if err := member.Reset(compressed); err != nil {
			return nil, err
		}
	}
}

func parseRaw(stream io.Reader, mediaType string) (Body, error) {
	data, err := io.ReadAll(stream)
	if err != nil {
		return Body{}, err
	}
	kind, subtype, _ := strings.Cut(mediaType, "/")
	suffix := ""
	if i := strings.LastIndexByte(subtype, '+'); i >= 0 {
		subtype, suffix = subtype[:i], subtype[i+1:]
	}
	if kind == "" || kind == "text" || subtype == "xml" || suffix == "xml" {
		return Body{Value: jsvalue.Str(string(decodeUTF8(data)))}, nil
	}
	if kind == "application" && subtype != "octet-stream" && subtype != "cbor" &&
		subtype != "x-protobuf" && isNodeREDText(data) {
		return Body{Value: jsvalue.Str(string(data))}, nil
	}
	return Body{Buffer: data}, nil
}

// The http-in raw parser's is-utf8 check also excludes ASCII control bytes
// other than tab, LF and CR when deciding whether to keep a Buffer.
func isNodeREDText(data []byte) bool {
	for _, c := range data {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' || c == 0x7f {
			return false
		}
	}
	return utf8.Valid(data)
}

func decodeUTF8(data []byte) []byte {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if utf8.Valid(data) {
		return data
	}
	decoded := make([]byte, 0, len(data))
	for len(data) != 0 {
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			// Node emits one replacement for the longest incomplete prefix.
			for size < len(data) && !utf8.FullRune(data[:size+1]) {
				size++
			}
		}
		decoded = utf8.AppendRune(decoded, r)
		data = data[size:]
	}
	return decoded
}
