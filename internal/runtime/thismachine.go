package runtime

import (
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/obstalabs/hivebus/internal/loopback"
)

// WO-477: what a server with login off answers to a web page, or to a request that names another host.
var errNotFromThisMachine = errors.New("this server has login off and serves only programs on this machine: " +
	"requests from web pages, or naming another host, are refused")

// WO-477@v1: what a server with login off answers to a connection from another machine or a container.
var errFromElsewhere = errors.New("this server runs without login and answers only this machine; " +
	"turn login on to use it from a container or another machine")

// WO-477: with login off the address is the only guard, so every request passes this one check before any
// route reads or stores anything.
func onlyThisMachine(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// WO-477@v1: the address of the connection itself, never a forwarding header
		if !fromThisMachine(r.RemoteAddr) {
			writeError(w, http.StatusForbidden, errFromElsewhere)
			return
		}
		if fromWebPage(r) || !loopback.Host(hostName(r.Host)) {
			writeError(w, http.StatusForbidden, errNotFromThisMachine)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WO-477@v1: whether a connection comes from a loopback address, IPv4-mapped ones included. serve listens on TCP
// only, so an address that is not an IP address is refused.
func fromThisMachine(remoteAddress string) bool {
	host, _, err := net.SplitHostPort(remoteAddress)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// WO-477: browsers mark what pages send; programs send neither header. A browser's own address bar says "none".
func fromWebPage(r *http.Request) bool {
	if _, sent := r.Header["Origin"]; sent {
		return true
	}
	// WO-477@v2: any page, one of this server's own origin included, since this server serves none
	site := r.Header.Get("Sec-Fetch-Site")
	return site != "" && site != "none"
}

// WO-477: the host a request names, without port or brackets.
func hostName(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return strings.Trim(hostport, "[]")
}
