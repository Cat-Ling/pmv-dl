package downloader

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func TestEngine_AutoRemuxTSAndOptOut(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	seg := makeTSSample(t, dir, "auto.ts", "navy")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pl.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n/seg.ts\n#EXT-X-ENDLIST\n"))
		case "/seg.ts":
			_, _ = w.Write(seg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	res := &extractor.Result{
		Type: extractor.ResultTypeVideo,
		Video: &extractor.VideoResult{
			Title:     "autoremux",
			StreamURL: srv.URL + "/pl.m3u8",
		},
	}

	// Default with ffmpeg available -> auto-remuxes .ts to .mp4.
	out1 := t.TempDir()
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: out1}); err != nil {
		t.Fatalf("Download auto-remux failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out1, "autoremux.mp4")); err != nil {
		t.Fatalf("expected auto-remuxed autoremux.mp4: %v", err)
	}

	// Explicit -remux-video ts -> keeps raw .ts.
	out2 := t.TempDir()
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: out2, RemuxVideo: "ts"}); err != nil {
		t.Fatalf("Download opt-out failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out2, "autoremux.ts")); err != nil {
		t.Fatalf("expected raw autoremux.ts with RemuxVideo=ts: %v", err)
	}

	// Without ffmpeg in PATH -> keeps raw .ts cleanly without error.
	t.Setenv("PATH", t.TempDir())
	out3 := t.TempDir()
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: out3}); err != nil {
		t.Fatalf("Download without ffmpeg failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out3, "autoremux.ts")); err != nil {
		t.Fatalf("expected raw autoremux.ts without ffmpeg: %v", err)
	}
}
