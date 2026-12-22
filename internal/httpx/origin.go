// Package httpx contains small HTTP helpers shared by the server and tunnel layers.
package httpx

import (
	"net/http"
	"net/url"
	"strings"
)

// SameOrigin allows non-browser clients without an Origin header and browser
// requests whose Origin host matches the request Host.
func SameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
