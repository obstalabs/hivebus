// Package loopback names the addresses that mean "this machine".
package loopback

import (
	"net"
	"strings"
)

// WO-153: localhost, its form with a trailing dot and loopback IP addresses mean this machine; nothing else does.
func Host(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
