package util

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
)

// validURLSchemes lists URL schemes accepted for external resource URLs
// (camera feeds, notification endpoints). file://, gopher://, etc. are blocked
// to prevent SSRF against internal services and local file disclosure.
var validURLSchemes = map[string]bool{
	"http":  true,
	"https": true,
	"rtsp":  true,
}

// ValidateExternalURL checks that raw is a well-formed URL with an allowed
// scheme. An empty string is treated as "not configured" and returns nil so
// callers can skip validation for optional fields. Use this at API/config
// boundaries before persisting or dialing user-supplied URLs.
func ValidateExternalURL(raw string) error {
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme == "" {
		return fmt.Errorf("URL scheme is required (use http, https, or rtsp)")
	}
	if !validURLSchemes[parsed.Scheme] {
		return fmt.Errorf("URL scheme %q not allowed (use http, https, or rtsp)", parsed.Scheme)
	}
	// LAN cameras are fine; link-local (cloud metadata) and multicast are not.
	host := parsed.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
			return fmt.Errorf("URL address %s not allowed", ip)
		}
	} else if numericHostPattern.MatchString(host) {
		return fmt.Errorf("URL host %q is not a valid address", host)
	}
	return nil
}

// numericHostPattern matches hex, decimal and short IPv4 spellings that
// resolvers accept but netip does not.
var numericHostPattern = regexp.MustCompile(`(?i)^(?:0x[0-9a-f]+|\d+)(?:\.(?:0x[0-9a-f]+|\d+))*$`)
