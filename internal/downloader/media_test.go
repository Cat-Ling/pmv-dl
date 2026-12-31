package downloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func TestDownloadImageConcurrentAndStdoutError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("pngdata-" + r.URL.Path))
	}))
	defer srv.Close()

	ir := &extractor.ImageResult{
		Title: "gallery",
		ImageURLs: []string{
			srv.URL + "/1.png",
			srv.URL + "/2.png",
			srv.URL + "/3.png",
			srv.URL + "/4.png",
		},
	}

	if err := DownloadImage(context.Background(), srv.Client(), ir, common.DownloadOptions{
		OutputDir: "-",
		ToStdout:  true,
	}); err == nil {
		t.Fatal("expected error when downloading images to stdout")
	}

	outDir := t.TempDir()
	if err := DownloadImage(context.Background(), srv.Client(), ir, common.DownloadOptions{
		OutputDir: outDir,
		Threads:   3,
	}); err != nil {
		t.Fatalf("DownloadImage failed: %v", err)
	}

	for i := range 4 {
		p := filepath.Join(outDir, fmt.Sprintf("gallery_%d.png", i))
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing image %s: %v", p, err)
		}
		want := fmt.Sprintf("pngdata-/%d.png", i+1)
		if !bytes.Equal(data, []byte(want)) {
			t.Errorf("%s = %q, want %q", p, data, want)
		}
	}
}

func TestDownloadPlaylistFiltersAndAllFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.mp4", "/v2.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("vid-" + r.URL.Path))
		case "/img1.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("img1"))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	pr := &extractor.PlaylistResult{
		Title: "mix",
		Entries: []extractor.PlaylistEntry{
			{Type: extractor.ResultTypeVideo, Title: "v1", StreamURL: srv.URL + "/v1.mp4"},
			{Type: extractor.ResultTypeImage, Title: "img1", ImageURLs: []string{srv.URL + "/img1.png"}},
			{Type: extractor.ResultTypeVideo, Title: "v2", StreamURL: srv.URL + "/v2.mp4"},
		},
	}

	// NoImages + PlaylistItems "1,2" -> only v1.
	out1 := t.TempDir()
	if err := DownloadPlaylist(context.Background(), srv.Client(), pr, common.DownloadOptions{
		OutputDir:     out1,
		PlaylistItems: "1,2",
		NoImages:      true,
	}); err != nil {
		t.Fatalf("DownloadPlaylist failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out1, "mix", "v1.mp4")); err != nil {
		t.Fatalf("expected v1.mp4: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out1, "mix", "img1.png")); !os.IsNotExist(err) {
		t.Fatalf("expected img1.png to be skipped with -no-images")
	}

	// ImagesOnly -> only img1.
	out2 := t.TempDir()
	if err := DownloadPlaylist(context.Background(), srv.Client(), pr, common.DownloadOptions{
		OutputDir:  out2,
		ImagesOnly: true,
	}); err != nil {
		t.Fatalf("DownloadPlaylist images-only failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out2, "mix", "img1.png")); err != nil {
		t.Fatalf("expected img1.png: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out2, "mix", "v1.mp4")); !os.IsNotExist(err) {
		t.Fatalf("expected v1.mp4 to be skipped with -images-only")
	}

	// All failing items -> error returned.
	badPR := &extractor.PlaylistResult{
		Title: "bad",
		Entries: []extractor.PlaylistEntry{
			{Type: extractor.ResultTypeVideo, Title: "missing", StreamURL: srv.URL + "/404.mp4"},
		},
	}
	if err := DownloadPlaylist(context.Background(), srv.Client(), badPR, common.DownloadOptions{
		OutputDir: t.TempDir(),
	}); err == nil {
		t.Fatal("expected error when all playlist items fail")
	}

	// Partial failure -> ErrPartialSuccess returned.
	partialPR := &extractor.PlaylistResult{
		Title: "partial",
		Entries: []extractor.PlaylistEntry{
			{Type: extractor.ResultTypeVideo, Title: "ok", StreamURL: srv.URL + "/v1.mp4"},
			{Type: extractor.ResultTypeVideo, Title: "bad", StreamURL: srv.URL + "/404.mp4"},
		},
	}
	if err := DownloadPlaylist(context.Background(), srv.Client(), partialPR, common.DownloadOptions{
		OutputDir: t.TempDir(),
	}); !errors.Is(err, common.ErrPartialSuccess) {
		t.Fatalf("expected ErrPartialSuccess, got %v", err)
	}
}
