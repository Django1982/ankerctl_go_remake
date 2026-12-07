package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRefuseNonPublicAddr(t *testing.T) {
	for addr, wantErr := range map[string]bool{
		"127.0.0.1:80": true, "192.168.1.2:80": true, "169.254.169.254:80": true,
		"100.100.1.1:80": true, "[::1]:80": true, "[::ffff:10.0.0.1]:80": true,
		"0.0.0.0:80": true, "93.184.215.14:443": false,
	} {
		if err := refuseNonPublicAddr("tcp", addr, nil); (err != nil) != wantErr {
			t.Errorf("%s: err = %v, wantErr %v", addr, err, wantErr)
		}
	}
}

func TestFetchPrinterFilePreviewRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("loopback server was reached")
	}))
	defer srv.Close()
	if _, _, err := fetchPrinterFilePreview(srv.URL); err == nil {
		t.Fatal("expected error")
	}
}
