package downloader

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func testModTime() time.Time { return time.Unix(1700000000, 0).UTC() }

func TestDirectSegmentedMultiRangeAndFallback(t *testing.T) {
	// 3 MiB deterministic payload triggers segmented multi-range mode (>= 2 MiB, threads > 1).
	payload := make([]byte, 3<<20)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}

	var rangeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			rangeHits.Add(1)
		}
		http.ServeContent(w, r, "big.mp4", testModTime(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	outDir := t.TempDir()
	out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "segmented",
		StreamURL: srv.URL + "/big.mp4",
	}, common.DownloadOptions{
		OutputDir: outDir,
		Threads:   3,
	})
	if err != nil {
		t.Fatalf("segmented download failed: %v", err)
	}
	if rangeHits.Load() < 2 {
		t.Fatalf("expected multiple Range requests, got %d", rangeHits.Load())
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("segmented content mismatch (got=%d, want=%d, err=%v)", len(got), len(payload), err)
	}
	assertNoHiddenPartsDir(t, outDir)

	// Server claims Accept-Ranges: bytes on HEAD, then returns 200 OK on chunk GET -> automatic fallback.
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(payload)
		}
	}))
	defer fallbackSrv.Close()

	fbDir := t.TempDir()
	fbOut, err := DownloadVideo(t.Context(), fallbackSrv.Client(), &extractor.VideoResult{
		Title:     "fallback",
		StreamURL: fallbackSrv.URL + "/big.mp4",
	}, common.DownloadOptions{
		OutputDir: fbDir,
		Threads:   3,
	})
	if err != nil {
		t.Fatalf("fallback download failed: %v", err)
	}
	fbGot, err := os.ReadFile(fbOut)
	if err != nil || !bytes.Equal(fbGot, payload) {
		t.Fatalf("fallback content mismatch (got=%d, want=%d, err=%v)", len(fbGot), len(payload), err)
	}
	assertNoHiddenPartsDir(t, fbDir)
}

func TestDirectSingleMidStreamAutoResume(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "262144")
			return
		}
		if attempts.Add(1) == 1 && !strings.HasPrefix(r.Header.Get("Range"), "bytes=") {
			// Send partial bytes then cut the body short to trigger mid-stream auto-resume.
			w.Header().Set("Content-Length", "262144")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:65536])
			return
		}
		http.ServeContent(w, r, "resume.mp4", testModTime(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "resume_test",
		StreamURL: srv.URL + "/resume.mp4",
	}, common.DownloadOptions{
		OutputDir: t.TempDir(),
		Threads:   1,
	})
	if err != nil {
		t.Fatalf("mid-stream auto-resume failed: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed output mismatch (got=%d, want=%d, err=%v)", len(got), len(payload), err)
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected retry after mid-stream truncation, got %d attempt(s)", attempts.Load())
	}
}
