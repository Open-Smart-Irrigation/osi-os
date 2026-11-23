package main

import (
	"net/http"
	"net/url"
	"strings"

	"osi-edge/internal/httpbody"
)

// Route table. Each area registers its routes from its own file in an init
// function, so parallel ports do not edit a shared switch:
//
//	func init() { register("GET", "/api/devices/:deveui", (*backend).getDevice) }
//
// Matching follows Express as Node-RED configures it: case-insensitive, an
// optional trailing slash, and ":name" segments that match one non-empty
// path segment, URL-decoded.
type params map[string]string

type handlerFunc func(b *backend, w http.ResponseWriter, r *http.Request, p params, body httpbody.Body)

type route struct {
	method   string
	segments []string
	handler  handlerFunc
}

var routes []route

func register(method, pattern string, handler handlerFunc) {
	routes = append(routes, route{method: method, segments: split(pattern), handler: handler})
}

func split(path string) []string {
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(path, "/"), "/")
}

func (rt route) match(segments []string) (params, bool) {
	if len(segments) != len(rt.segments) {
		return nil, false
	}
	var p params
	for i, want := range rt.segments {
		got := segments[i]
		if strings.HasPrefix(want, ":") {
			if got == "" {
				return nil, false
			}
			value, err := url.PathUnescape(got)
			if err != nil {
				return nil, false
			}
			if p == nil {
				p = params{}
			}
			p[want[1:]] = value
			continue
		}
		if !strings.EqualFold(want, got) {
			return nil, false
		}
	}
	return p, true
}

// lookup returns the handler for method and path, and the Allow list Express
// would answer an unhandled OPTIONS with (registration order, HEAD after GET).
func lookup(method, path string) (handlerFunc, params, string) {
	segments := split(path)
	var allow []string
	seen := map[string]bool{}
	var found handlerFunc
	var foundParams params
	for _, rt := range routes {
		p, ok := rt.match(segments)
		if !ok {
			continue
		}
		if !seen[rt.method] {
			seen[rt.method] = true
			allow = append(allow, rt.method)
			if rt.method == "GET" && !seen["HEAD"] {
				seen["HEAD"] = true
				allow = append(allow, "HEAD")
			}
		}
		if found == nil && (rt.method == method || (method == "HEAD" && rt.method == "GET")) {
			found, foundParams = rt.handler, p
		}
	}
	return found, foundParams, strings.Join(allow, ",")
}
