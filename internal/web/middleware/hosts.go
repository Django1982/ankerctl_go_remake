package middleware

import (
	"net"
	"net/netip"
	"os"
	"strings"
)

// localSuffixes cannot be pointed at an arbitrary address by a public DNS owner.
var localSuffixes = []string{".local", ".localhost", ".lan", ".home", ".home.arpa", ".internal", ".fritz.box", ".ts.net"}

// isTrustedHost defends keyless installs against DNS rebinding: a page on a
// public name that resolves to this server would otherwise count as same-origin.
func isTrustedHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range localSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	for _, allowed := range strings.Split(os.Getenv("ANKERCTL_ALLOWED_HOSTS"), ",") {
		if host == strings.ToLower(strings.TrimSpace(allowed)) {
			return true
		}
	}
	return false
}
