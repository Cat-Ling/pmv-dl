package common

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestSanitizeHTTPHeaders(t *testing.T) {
	in := map[string]string{
		"User-Agent":        "CustomAgent",
		"Range":             "bytes=0-10",
		"Host":              "evil.example",
		"Connection":        "keep-alive",
		":authority":        "example.com",
		"X-Injected":        "ok\r\nX-Evil: 1",
		"X-Bad-Key\r\nEvil": "val",
		"X-Keep":            "value",
	}
	got := SanitizeHTTPHeaders(in)
	if got["User-Agent"] != "CustomAgent" || got["X-Keep"] != "value" {
		t.Fatalf("expected valid headers preserved, got %#v", got)
	}
	for _, blocked := range []string{"Range", "Host", "Connection", ":authority", "X-Injected", "X-Bad-Key\r\nEvil"} {
		if _, exists := got[blocked]; exists {
			t.Errorf("expected header %q to be stripped, got %#v", blocked, got)
		}
	}
}

func TestOriginAndSecFetchSite(t *testing.T) {
	if got := OriginFromURL("https://example.com:8443/video/1?a=b"); got != "https://example.com:8443" {
		t.Errorf("OriginFromURL = %q, want https://example.com:8443", got)
	}
	if got := OriginFromURL("ftp://example.com/file"); got != "" {
		t.Errorf("OriginFromURL(ftp) = %q, want empty", got)
	}

	target, _ := url.Parse("https://cdn.example.com/seg.ts")
	cases := []struct {
		ref  string
		want string
	}{
		{"", "none"},
		{"https://cdn.example.com/page", "same-origin"},
		{"https://example.com/watch", "same-site"},
		{"https://other.net/embed", "cross-site"},
	}
	for _, tc := range cases {
		if got := ComputeSecFetchSite(target, tc.ref); got != tc.want {
			t.Errorf("ComputeSecFetchSite(%s, %q) = %q, want %q", target, tc.ref, got, tc.want)
		}
	}
}

func TestBuildBrowserRequestHeaders(t *testing.T) {
	target, _ := url.Parse("https://cdn.other.net/video.mp4")
	got := BuildBrowserRequestHeaders(target, map[string]string{
		"Sec-Fetch-Site":           "none",
		"Sec-Fetch-Storage-Access": "none",
		"Range":                    "bytes=0-1",
	}, "https://example.com/watch", "sid=abc")

	if got["Origin"] != "https://example.com" {
		t.Errorf("Origin = %q, want https://example.com", got["Origin"])
	}
	if got["Sec-Fetch-Site"] != "cross-site" {
		t.Errorf("Sec-Fetch-Site = %q, want cross-site", got["Sec-Fetch-Site"])
	}
	if _, ok := got["Sec-Fetch-Storage-Access"]; ok {
		t.Errorf("expected Sec-Fetch-Storage-Access removed when Referer is present")
	}
	if _, ok := got["Range"]; ok {
		t.Errorf("expected Range removed")
	}
	if got["Cookie"] != "sid=abc" {
		t.Errorf("Cookie = %q, want sid=abc", got["Cookie"])
	}
}

func TestProbeRemoteFileRangeFallback(t *testing.T) {
	payload := []byte("0123456789abcdef")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/16")
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Disposition", `attachment; filename*=UTF-8''my%20video.mp4`)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		http.Error(w, "unexpected", http.StatusBadRequest)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL + "/stream")
	probe, err := ProbeRemoteFile(t.Context(), srv.Client(), u, "https://example.com/", nil)
	if err != nil {
		t.Fatalf("ProbeRemoteFile failed: %v", err)
	}
	if probe.TotalSize != 16 || !probe.Resumable || probe.DispositionFilename != "my video.mp4" {
		t.Fatalf("unexpected probe: %+v", probe)
	}
}

func TestSafeReplaceFileAndDispositionRFC5987(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.tmp")
	dst := filepath.Join(dir, "dst.mp4")
	if err := os.WriteFile(src, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := SafeReplaceFile(src, dst); err != nil {
		t.Fatalf("SafeReplaceFile failed: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "hello" {
		t.Fatalf("dst = %q (err=%v), want hello", data, err)
	}

	h := http.Header{}
	h.Set("Content-Disposition", `attachment; filename*=UTF-8''test%20clip%20%281%29.mp4`)
	if got := DispositionFilename(h); got != "test clip (1).mp4" {
		t.Errorf("DispositionFilename = %q, want %q", got, "test clip (1).mp4")
	}
}
