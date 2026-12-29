package loopback

import "testing"

// WO-153: which host names count as this machine
func TestHost(t *testing.T) {
	local := []string{"localhost", "localhost.", "LocalHost", "127.0.0.1", "127.255.0.9", "::1", "::ffff:127.0.0.1"}
	for _, host := range local {
		if !Host(host) {
			t.Errorf("Host(%q) = false, want true", host)
		}
	}
	other := []string{"", "0.0.0.0", "::", "10.0.0.1", "192.168.1.2", "example.com", "localhost.example.com",
		"localhost..", "127.1", "127.0.0.1.example.com", "::1%lo0", "bus.localhost"}
	for _, host := range other {
		if Host(host) {
			t.Errorf("Host(%q) = true, want false", host)
		}
	}
}
