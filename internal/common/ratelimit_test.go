package common

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"reflect"
	"testing"
	"time"
)

func TestParseRateLimit(t *testing.T) {
	tests := []struct {
		spec    string
		want    int64
		wantErr bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"0K", 0, false},
		{"1000", 1000, false},
		{"500B", 500, false},
		{"500K", 500 * 1024, false},
		{"500k", 500 * 1024, false},
		{"500KB", 500 * 1024, false},
		{"500K/s", 500 * 1024, false},
		{"2M", 2 * 1024 * 1024, false},
		{"1.5MiB", int64(1.5 * 1024 * 1024), false},
		{"1G", 1024 * 1024 * 1024, false},
		{"-100K", 0, true},
		{"abc", 0, true},
		{"10T", 0, true},
		{"K", 0, true},
	}

	for _, tt := range tests {
		got, err := ParseRateLimit(tt.spec)
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseRateLimit(%q) error = %v, wantErr %v", tt.spec, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseRateLimit(%q) = %d, want %d", tt.spec, got, tt.want)
		}
	}
}

func TestRateLimiterThroughputAndCancel(t *testing.T) {
	// 100 KiB/s, read 120 KiB -> burst is 64 KiB, remaining 56 KiB takes ~0.56s.
	rl := NewRateLimiter(100 * 1024)
	data := bytes.Repeat([]byte("a"), 120*1024)
	r := NewRateLimitedReader(context.Background(), bytes.NewReader(data), rl)

	start := time.Now()
	out, err := io.ReadAll(r)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if len(out) != len(data) {
		t.Fatalf("got %d bytes, want %d", len(out), len(data))
	}
	if elapsed < 350*time.Millisecond {
		t.Errorf("expected rate limiter to slow read (>=350ms), took %v", elapsed)
	}

	// Cancellation should interrupt wait promptly.
	rlSlow := NewRateLimiter(1024)
	_ = rlSlow.Wait(context.Background(), 1024) // drain burst
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := rlSlow.Wait(ctx, 10240); err == nil {
		t.Error("expected context cancellation error from Wait")
	}
}

func TestSplitShellArgs(t *testing.T) {
	tests := []struct {
		input   string
		want    []string
		wantErr bool
	}{
		{"", nil, false},
		{"--limit-rate 500k", []string{"--limit-rate", "500k"}, false},
		{`-A "My User Agent" --retry 3`, []string{"-A", "My User Agent", "--retry", "3"}, false},
		{`--header 'X-Foo: bar baz'`, []string{"--header", "X-Foo: bar baz"}, false},
		{`--proxy http://127.0.0.1:8080`, []string{"--proxy", "http://127.0.0.1:8080"}, false},
		{`-A "unclosed`, nil, true},
		{`trailing\`, nil, true},
	}

	for _, tt := range tests {
		got, err := SplitShellArgs(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("SplitShellArgs(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("SplitShellArgs(%q) = %#v, want %#v", tt.input, got, tt.want)
		}
	}
}

func TestExportRequestHeadersScoping(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	origin, _ := url.Parse("https://example.com/video/1")
	sameSiteCDN, _ := url.Parse("https://cdn.example.com/seg.ts")
	thirdPartyCDN, _ := url.Parse("https://other.net/seg.ts")

	jar.SetCookies(origin, []*http.Cookie{{Name: "session", Value: "secret", Domain: "example.com", Path: "/"}})
	client := &http.Client{
		Jar: jar,
		Transport: &scopedHeaderTransport{
			targetURL: origin,
			headers: []scopedHeaderEntry{
				{name: "Authorization", value: "Bearer tok", sensitive: true},
				{name: "X-Custom", value: "hello", sensitive: false},
			},
		},
	}

	sameHdrs := ExportRequestHeaders(client, sameSiteCDN, "https://example.com/", map[string]string{"X-Extra": "1"})
	if sameHdrs["Authorization"] != "Bearer tok" {
		t.Errorf("expected Authorization on same registrable domain, got %#v", sameHdrs)
	}
	if sameHdrs["Cookie"] != "session=secret" {
		t.Errorf("expected Cookie on same registrable domain, got %#v", sameHdrs)
	}
	if sameHdrs["X-Custom"] != "hello" || sameHdrs["X-Extra"] != "1" || sameHdrs["Referer"] != "https://example.com/" {
		t.Errorf("unexpected same-origin headers: %#v", sameHdrs)
	}

	crossHdrs := ExportRequestHeaders(client, thirdPartyCDN, "https://example.com/", nil)
	if _, leaked := crossHdrs["Authorization"]; leaked {
		t.Errorf("Authorization leaked to third-party origin: %#v", crossHdrs)
	}
	if _, leaked := crossHdrs["Cookie"]; leaked {
		t.Errorf("Cookie leaked to third-party origin: %#v", crossHdrs)
	}
	if crossHdrs["X-Custom"] != "hello" {
		t.Errorf("expected non-sensitive header on third-party origin, got %#v", crossHdrs)
	}
}
