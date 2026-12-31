package extractor

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"pmv-dl/internal/common"
)

func TestFapTapAPIFallbackOn404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/12345":
			http.Error(w, "Page Not Found", http.StatusNotFound)
		case "/api/videos/12345":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"name":"Softdeleted Clip","stream_url_selfhosted":"79ea1379-30f6-4a0a-bd25-5cbc8c254ad4","thumbnail_url":"https://vz-3d77bc0a-a87.b-cdn.net/79ea1379-30f6-4a0a-bd25-5cbc8c254ad4/thumbnail.jpg"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ext := &FapTapExtractor{}
	targetURL, _ := url.Parse(srv.URL + "/v/12345")
	res, err := ext.Extract(t.Context(), srv.Client(), targetURL, common.DownloadOptions{})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if res.Video == nil {
		t.Fatalf("expected video result, got %+v", res)
	}
	if res.Video.Title != "Softdeleted Clip" {
		t.Errorf("Title = %q, want %q", res.Video.Title, "Softdeleted Clip")
	}
	wantStream := "https://vz-3d77bc0a-a87.b-cdn.net/79ea1379-30f6-4a0a-bd25-5cbc8c254ad4/playlist.m3u8"
	if res.Video.StreamURL != wantStream {
		t.Errorf("StreamURL = %q, want %q", res.Video.StreamURL, wantStream)
	}
	wantThumb := "https://vz-3d77bc0a-a87.b-cdn.net/79ea1379-30f6-4a0a-bd25-5cbc8c254ad4/thumbnail.jpg"
	if res.Video.ThumbnailURL != wantThumb {
		t.Errorf("ThumbnailURL = %q, want %q", res.Video.ThumbnailURL, wantThumb)
	}
}

func TestFapTapLiveSoftDeleted(t *testing.T) {
	if os.Getenv("PMVDL_LIVE_TESTS") != "1" {
		t.Skip("skipping live network test; set PMVDL_LIVE_TESTS=1 to run")
	}
	client, err := common.NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	targetURL, _ := url.Parse("https://faptap.net/v/2117497152488869889")
	ext := Find(targetURL)
	if ext == nil || ext.Name() != "faptap" {
		t.Fatalf("expected faptap extractor, got %v", ext)
	}
	res, err := ext.Extract(t.Context(), client, targetURL, common.DownloadOptions{})
	if err != nil {
		t.Fatalf("FapTap Extract failed: %v", err)
	}
	if res.Video == nil || !strings.Contains(res.Video.StreamURL, "79ea1379-30f6-4a0a-bd25-5cbc8c254ad4/playlist.m3u8") {
		t.Fatalf("unexpected result: %+v", res.Video)
	}
}
