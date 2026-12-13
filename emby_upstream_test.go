package main

import (
	"net"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestEmbyUpstreamBaseUsesLoopbackWhenPortLocal(t *testing.T) {
	srv := httptest.NewServer(nil)
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	configured := "http://example.invalid:" + u.Port()
	es := EmbyServer{Name: "test-loopback", URL: configured}
	defer embyUpstreamCache.Delete("test-loopback|" + configured)

	got := embyUpstreamBase(es)
	want := "http://127.0.0.1:" + u.Port()
	if got != want {
		t.Fatalf("loopback = %q, want %q", got, want)
	}
	if base, local := embyLocalBase(es); !local || base != want {
		t.Fatalf("local = %q, %v; want %q, true", base, local, want)
	}
}

func TestEmbyUpstreamBaseFallsBackWhenPortClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	configured := "http://example.invalid:" + itoa(port)
	es := EmbyServer{Name: "test-fallback", URL: configured}
	defer embyUpstreamCache.Delete("test-fallback|" + configured)

	if got := embyUpstreamBase(es); got != configured {
		t.Fatalf("fallback = %q, want %q", got, configured)
	}
	if _, local := embyLocalBase(es); local {
		t.Fatal("closed local port must not be treated as local Emby")
	}
}

func TestEmbyUpstreamBaseKeepsLoopbackConfig(t *testing.T) {
	es := EmbyServer{Name: "test-local", URL: "http://127.0.0.1:28896/"}
	if got := embyUpstreamBase(es); got != "http://127.0.0.1:28896" {
		t.Fatalf("loopback config = %q", got)
	}
	if base, local := embyLocalBase(es); !local || base != "http://127.0.0.1:28896" {
		t.Fatalf("local config = %q, %v", base, local)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
