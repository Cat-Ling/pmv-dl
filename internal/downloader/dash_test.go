package downloader

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func TestDASH_SegmentTemplateAndMux(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()

	// Generate separate fMP4 video (640x360) and audio (aac) DASH assets via ffmpeg.
	if out, err := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=teal:s=640x360:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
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

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "dash_clip",
		StreamURL: srv.URL + "/manifest.mpd",
	}, common.DownloadOptions{
		OutputDir: t.TempDir(),
		Quality:   "360",
		Threads:   2,
	})
	if err != nil {
		t.Fatalf("DownloadVideo DASH failed: %v", err)
	}
	streams := probeStreams(t, out)
	if !strings.Contains(streams, "video") || !strings.Contains(streams, "audio") {
		t.Fatalf("expected muxed video+audio in DASH output %s, got %q", out, streams)
	}
}

func TestDASH_ParseErrorsAndSegmentList(t *testing.T) {
	u, _ := url.Parse("https://cdn.example.com/vod/manifest.mpd")

	// Live dynamic MPD rejected.
	if _, err := ParseDASHManifest([]byte(`<MPD type="dynamic"><Period/></MPD>`), u); err == nil {
		t.Fatal("expected error for dynamic live DASH manifest")
	}

	// SegmentList with byte ranges.
	listMPD := `<MPD type="static" mediaPresentationDuration="PT2S">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000" width="640" height="360">
        <SegmentList>
          <Initialization sourceURL="init.mp4" range="0-99"/>
          <SegmentURL media="seg1.m4s" mediaRange="100-599"/>
          <SegmentURL media="seg2.m4s" mediaRange="600-1099"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	m, err := ParseDASHManifest([]byte(listMPD), u)
	if err != nil {
		t.Fatalf("ParseDASHManifest SegmentList failed: %v", err)
	}
	if len(m.Video) != 1 || m.Video[0].InitRange == nil || m.Video[0].InitRange.Limit != 100 || len(m.Video[0].Segments) != 2 {
		t.Fatalf("unexpected parsed SegmentList: %+v", m.Video)
	}
	if m.Video[0].Segments[1].Offset != 600 || m.Video[0].Segments[1].Limit != 500 {
		t.Fatalf("unexpected seg2 range: %+v", m.Video[0].Segments[1])
	}
}
