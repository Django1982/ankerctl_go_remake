package middleware

import "testing"

func TestOctoStatusPathsAreGuarded(t *testing.T) {
	for _, path := range []string{"/api/printer", "/api/job"} {
		if !isPrinterControlPath(path) {
			t.Errorf("%s must be guarded", path)
		}
	}
	if isPrinterControlPath("/api/printers") {
		t.Error("/api/printers must stay reachable")
	}
}
