package downloader

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func TestDedup_HLSAutoRemuxSkipsSecondRun(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	seg := makeTSSample(t, t.TempDir(), "remux.ts", "teal")

	var segHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pl.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n/seg.ts\n#EXT-X-ENDLIST\n"))
		case "/seg.ts":
			segHits.Add(1)
			_, _ = w.Write(seg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	res := &extractor.Result{
		Type: extractor.ResultTypeVideo,
		Video: &extractor.VideoResult{
			Title:     "dedup_clip",
			StreamURL: srv.URL + "/pl.m3u8",
		},
	}

	outDir := t.TempDir()
	// Run 1: downloads and auto-remuxes dedup_clip.ts -> dedup_clip.mp4.
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir}); err != nil {
		t.Fatalf("first Download failed: %v", err)
	}
	if segHits.Load() != 1 {
		t.Fatalf("expected 1 segment hit on run 1, got %d", segHits.Load())
	}
	if _, err := os.Stat(filepath.Join(outDir, "dedup_clip.mp4")); err != nil {
		t.Fatalf("expected dedup_clip.mp4: %v", err)
	}

	// Run 2: skips because auto-remuxed dedup_clip.mp4 already exists.
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir}); err != nil {
		t.Fatalf("second Download failed: %v", err)
	}
	if segHits.Load() != 1 {
		t.Fatalf("expected second run to skip (still 1 hit), got %d", segHits.Load())
	}
	if _, err := os.Stat(filepath.Join(outDir, "dedup_clip_1.mp4")); !os.IsNotExist(err) {
		t.Fatalf("did not expect duplicate dedup_clip_1.mp4")
	}

	// Run 3: ForceOverwrites re-downloads and overwrites dedup_clip.mp4.
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir, ForceOverwrites: true}); err != nil {
		t.Fatalf("force overwrite Download failed: %v", err)
	}
	if segHits.Load() != 2 {
		t.Fatalf("expected ForceOverwrites to re-download (2 hits), got %d", segHits.Load())
	}
}

func TestDedup_HLSRawTSRangeAndSuffix(t *testing.T) {
	dir := t.TempDir()
	_ = makeTSSample(t, dir, "a.ts", "navy")
	_ = makeTSSample(t, dir, "b.ts", "maroon")

	var fullHitsA, fullHitsB atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n/a.ts\n#EXT-X-ENDLIST\n"))
		case "/b.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n/b.ts\n#EXT-X-ENDLIST\n"))
		case "/a.ts":
			if r.Header.Get("Range") == "" {
				fullHitsA.Add(1)
			}
			http.ServeFile(w, r, filepath.Join(dir, "a.ts"))
		case "/b.ts":
			if r.Header.Get("Range") == "" {
				fullHitsB.Add(1)
			}
			http.ServeFile(w, r, filepath.Join(dir, "b.ts"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	outDir := t.TempDir()
	opts := common.DownloadOptions{OutputDir: outDir, RemuxVideo: "ts"}
	resA := &extractor.Result{Type: extractor.ResultTypeVideo, Video: &extractor.VideoResult{Title: "same_title", StreamURL: srv.URL + "/a.m3u8"}}
	resB := &extractor.Result{Type: extractor.ResultTypeVideo, Video: &extractor.VideoResult{Title: "same_title", StreamURL: srv.URL + "/b.m3u8"}}

	if err := Download(t.Context(), srv.Client(), resA, opts); err != nil {
		t.Fatalf("download A failed: %v", err)
	}
	if err := Download(t.Context(), srv.Client(), resA, opts); err != nil {
		t.Fatalf("repeat download A failed: %v", err)
	}
	if fullHitsA.Load() != 1 {
		t.Fatalf("expected repeat A to skip (1 full download), got %d", fullHitsA.Load())
	}

	if err := Download(t.Context(), srv.Client(), resB, opts); err != nil {
		t.Fatalf("download B failed: %v", err)
	}
	if fullHitsB.Load() != 1 {
		t.Fatalf("expected B to download once, got %d", fullHitsB.Load())
	}
	if _, err := os.Stat(filepath.Join(outDir, "same_title_1.ts")); err != nil {
		t.Fatalf("expected same_title_1.ts for different video with same title: %v", err)
	}
}

func TestDedup_DASHSkipsSecondRun(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	if out, err := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=teal:s=320x240:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest",
		"-f", "dash",
		"-init_seg_name", "init-$RepresentationID$.m4s",
		"-media_seg_name", "chunk-$RepresentationID$-$Number%05d$.m4s",
		"-seg_duration", "1",
		filepath.Join(dir, "manifest.mpd"),
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg DASH generation failed: %v\n%s", err, out)
	}

	var m4sHits atomic.Int32
	fs := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Ext(r.URL.Path) == ".m4s" {
			m4sHits.Add(1)
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()

	res := &extractor.Result{
		Type: extractor.ResultTypeVideo,
		Video: &extractor.VideoResult{
			Title:     "dash_dedup",
			StreamURL: srv.URL + "/manifest.mpd",
		},
	}

	outDir := t.TempDir()
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir, Quality: "240"}); err != nil {
		t.Fatalf("DASH run 1 failed: %v", err)
	}
	firstHits := m4sHits.Load()
	if firstHits == 0 {
		t.Fatal("expected DASH segment requests on run 1")
	}

	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir, Quality: "240"}); err != nil {
		t.Fatalf("DASH run 2 failed: %v", err)
	}
	if m4sHits.Load() != firstHits {
		t.Fatalf("expected DASH run 2 to skip (%d hits), got %d", firstHits, m4sHits.Load())
	}
	if _, err := os.Stat(filepath.Join(outDir, "dash_dedup_1.mp4")); !os.IsNotExist(err) {
		t.Fatal("did not expect duplicate dash_dedup_1.mp4")
	}
}

func TestDedup_DirectDifferentSizeDoesNotOverwrite(t *testing.T) {
	payload := make([]byte, 200)
	for i := range payload {
		payload[i] = byte(i)
	}

	var getHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		getHits.Add(1)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	outDir := t.TempDir()
	existingPath := filepath.Join(outDir, "clip.mp4")
	original := make([]byte, 100)
	if err := os.WriteFile(existingPath, original, 0644); err != nil {
		t.Fatal(err)
	}

	res := &extractor.Result{
		Type: extractor.ResultTypeVideo,
		Video: &extractor.VideoResult{
			Title:     "clip",
			StreamURL: srv.URL + "/clip.mp4",
		},
	}

	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir}); err != nil {
		t.Fatalf("direct download failed: %v", err)
	}
	if got, _ := os.ReadFile(existingPath); len(got) != 100 {
		t.Fatalf("original clip.mp4 was overwritten (len=%d, want 100)", len(got))
	}
	if got, err := os.ReadFile(filepath.Join(outDir, "clip_1.mp4")); err != nil || len(got) != 200 {
		t.Fatalf("expected clip_1.mp4 with 200 bytes: err=%v len=%d", err, len(got))
	}
	hitsAfterFirst := getHits.Load()

	// Re-run: matches clip_1.mp4 (size 200) and skips without GET.
	if err := Download(t.Context(), srv.Client(), res, common.DownloadOptions{OutputDir: outDir}); err != nil {
		t.Fatalf("second direct download failed: %v", err)
	}
	if getHits.Load() != hitsAfterFirst {
		t.Fatalf("expected second direct run to skip (GET hits %d -> %d)", hitsAfterFirst, getHits.Load())
	}
}

func TestDedup_DownloadArchiveAndURLNormalization(t *testing.T) {
	k1 := ArchiveKeyForURL("https://PMVHaven.com/video/clip_123?from=home&token=abc&expires=999")
	k2 := ArchiveKeyForURL("https://pmvhaven.com/video/clip_123/?utm_source=feed&ref=nav")
	if k1 != k2 {
		t.Fatalf("expected normalized keys to match: %q vs %q", k1, k2)
	}
	k3 := ArchiveKeyForURL("https://example.com/watch?v=111")
	k4 := ArchiveKeyForURL("https://example.com/watch?v=222")
	if k3 == k4 {
		t.Fatalf("expected distinct identity params to differ: %q vs %q", k3, k4)
	}

	seg := makeTSSample(t, t.TempDir(), "arch.ts", "green")
	var segHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pl.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n/seg.ts\n#EXT-X-ENDLIST\n"))
		case "/seg.ts":
			segHits.Add(1)
			_, _ = w.Write(seg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	outDir := t.TempDir()
	archivePath := filepath.Join(t.TempDir(), "archive.txt")
	opts := common.DownloadOptions{OutputDir: outDir, DownloadArchive: archivePath}

	res1 := &extractor.Result{
		Type: extractor.ResultTypeVideo,
		Video: &extractor.VideoResult{
			Title:     "arch_clip",
			PageURL:   srv.URL + "/video/abc?token=one",
			StreamURL: srv.URL + "/pl.m3u8",
		},
	}
	if err := Download(t.Context(), srv.Client(), res1, opts); err != nil {
		t.Fatalf("archive run 1 failed: %v", err)
	}
	if segHits.Load() != 1 {
		t.Fatalf("expected 1 segment hit on run 1, got %d", segHits.Load())
	}

	// Delete downloaded output file and re-run with different ephemeral query param.
	_ = os.Remove(filepath.Join(outDir, "arch_clip.mp4"))
	_ = os.Remove(filepath.Join(outDir, "arch_clip.ts"))
	res2 := &extractor.Result{
		Type: extractor.ResultTypeVideo,
		Video: &extractor.VideoResult{
			Title:     "arch_clip",
			PageURL:   srv.URL + "/video/abc?from=home",
			StreamURL: srv.URL + "/pl.m3u8",
		},
	}
	if err := Download(t.Context(), srv.Client(), res2, opts); err != nil {
		t.Fatalf("archive run 2 failed: %v", err)
	}
	if segHits.Load() != 1 {
		t.Fatalf("expected archive to skip deleted file (still 1 hit), got %d", segHits.Load())
	}
}
