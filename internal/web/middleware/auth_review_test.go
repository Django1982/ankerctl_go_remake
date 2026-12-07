package middleware

import "testing"

func TestAuth_KeylessRefusesRebindableHosts(t *testing.T) {
	t.Setenv("ANKERCTL_ALLOWED_HOSTS", "printer.example.org")
	h := okAuth("")
	for host, want := range map[string]int{
		"127.0.0.1:4470": 200, "[::1]:4470": 200, "192.168.1.5": 200, "localhost:4470": 200,
		"nas:4470": 200, "nas.local": 200, "pi.fritz.box": 200, "box.tail1234.ts.net": 200,
		"printer.example.org:443": 200, "evil.example:4470": 403, "127.0.0.1.evil.example": 403,
	} {
		if got := serveGuard(h, "GET", "http://"+host+"/api/history", "", nil); got != want {
			t.Errorf("%s: status = %d, want %d", host, got, want)
		}
	}
}

func TestAuth_ForeignPageCannotTriggerSnapshot(t *testing.T) {
	h := okAuth("")
	const url = "http://localhost/api/snapshot"
	for name, hdr := range map[string]map[string]string{
		"fetch metadata": {"Sec-Fetch-Site": "cross-site"},
		"referer":        {"Referer": "http://evil.test/"},
	} {
		if got := serveGuard(h, "GET", url, "", hdr); got != 403 {
			t.Errorf("%s: status = %d, want 403", name, got)
		}
	}
	if got := serveGuard(h, "GET", url, "", nil); got != 200 {
		t.Errorf("script client: status = %d, want 200", got)
	}
}

func TestAuth_UntrustedProxyIsNotLockedOutAsOneClient(t *testing.T) {
	h := okAuth(guardKey)
	proxied := func(key string) map[string]string {
		return map[string]string{"X-Api-Key": key, "X-Forwarded-For": "203.0.113.9"}
	}
	for range maxKeyFailures + 1 {
		serveGuard(h, "GET", "/api/history", "127.0.0.1:1000", proxied("wrong"))
	}
	if got := serveGuard(h, "GET", "/api/history", "127.0.0.1:1000", proxied(guardKey)); got != 200 {
		t.Errorf("status = %d, want 200", got)
	}
}
