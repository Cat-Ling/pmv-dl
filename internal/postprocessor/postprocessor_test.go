package postprocessor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"pmv-dl/internal/common"
)

func TestParsePPA(t *testing.T) {
	tests := []struct {
		ppName string
		specs  []string
		want   []string
	}{
		{"ExtractAudio", []string{""}, nil},
		{"ExtractAudio", []string{"-b:a 192k"}, []string{"-b:a", "192k"}},
		{"ExtractAudio", []string{"ExtractAudio:-b:a 256k"}, []string{"-b:a", "256k"}},
		{"ExtractAudio", []string{"VideoRemuxer:-c copy"}, nil},
		{"ExtractAudio", []string{"FFmpeg:-loglevel quiet"}, []string{"-loglevel", "quiet"}},
		{"VideoRemuxer", []string{"default:-stats"}, []string{"-stats"}},
		{"ExtractAudio", []string{"ExtractAudio:-b:a 192k", "ExtractAudio:-ar 48000"}, []string{"-b:a", "192k", "-ar", "48000"}},
	}

	for _, tt := range tests {
		got := parsePPA(tt.ppName, tt.specs...)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("parsePPA(%q, %v) = %v; want %v", tt.ppName, tt.specs, got, tt.want)
		}
	}
}

func TestExecPP(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "sample.txt")
	if err := os.WriteFile(testFile, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	pp := &ExecPP{}
	info := &MediaInfo{
		FilePath: testFile,
		Title:    "Sample",
	}

	outMarker := filepath.Join(tmpDir, "executed.txt")
	opts := common.DownloadOptions{
		ExecCmd: "touch " + outMarker,
	}

	if err := pp.Run(context.Background(), info, opts); err != nil {
		t.Fatalf("ExecPP.Run failed: %v", err)
	}

	if _, err := os.Stat(outMarker); os.IsNotExist(err) {
		t.Fatalf("Expected %s to exist after ExecPP", outMarker)
	}

	outMarker2 := filepath.Join(tmpDir, "copied.txt")
	opts2 := common.DownloadOptions{
		ExecCmd: "cp {} " + outMarker2,
	}
	if err := pp.Run(context.Background(), info, opts2); err != nil {
		t.Fatalf("ExecPP.Run with {} failed: %v", err)
	}
	data, err := os.ReadFile(outMarker2)
	if err != nil || string(data) != "hello" {
		t.Fatalf("expected copied content 'hello', got %q (err=%v)", data, err)
	}
}

func TestQuoteShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX quote expectations")
	}
	tests := []struct {
		input string
		want  string
	}{
		{"simple.mp4", "'simple.mp4'"},
		{"file with spaces.mp4", "'file with spaces.mp4'"},
		{"file'with'quote.mp4", "'file'\\''with'\\''quote.mp4'"},
	}

	for _, tt := range tests {
		got := quoteShell(tt.input)
		if got != tt.want {
			t.Errorf("quoteShell(%q) = %q; want %q", tt.input, got, tt.want)
		}
	}
}

func makeSampleTS(t *testing.T, dir string) string {
	t.Helper()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	out := filepath.Join(dir, "sample.ts")
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=red:s=320x240:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest",
		"-f", "mpegts", out,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg sample.ts failed: %v\n%s", err, output)
	}
	return out
}

func makeSampleJPEG(t *testing.T, dir string) []byte {
	t.Helper()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	out := filepath.Join(dir, "thumb.jpg")
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=green:s=160x120:d=1",
		"-frames:v", "1", out,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg thumb.jpg failed: %v\n%s", err, output)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func ffprobeQuery(t *testing.T, file string, args ...string) string {
	t.Helper()
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	full := append([]string{"-v", "error"}, args...)
	full = append(full, file)
	out, err := exec.Command(ffprobeBin, full...).Output()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v", file, err)
	}
	return strings.TrimSpace(string(out))
}

func TestPipelineRemuxMetadataThumbnail(t *testing.T) {
	dir := t.TempDir()
	tsPath := makeSampleTS(t, dir)
	thumbBytes := makeSampleJPEG(t, dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(thumbBytes)
	}))
	defer srv.Close()

	ffmpegBin, _ := exec.LookPath("ffmpeg")
	info := &MediaInfo{
		FilePath:     tsPath,
		Title:        "Test Title",
		ThumbnailURL: srv.URL + "/thumb.jpg",
		HTTPClient:   srv.Client(),
	}
	opts := common.DownloadOptions{
		RemuxVideo:     "mp4",
		EmbedMetadata:  true,
		EmbedThumbnail: true,
		KeepVideo:      false,
		FFmpegLocation: filepath.Dir(ffmpegBin),
	}

	if err := RunPipeline(context.Background(), info, opts); err != nil {
		t.Fatalf("RunPipeline failed: %v", err)
	}

	wantPath := filepath.Join(dir, "sample.mp4")
	if info.FilePath != wantPath {
		t.Fatalf("expected FilePath %s, got %s", wantPath, info.FilePath)
	}
	if _, err := os.Stat(tsPath); !os.IsNotExist(err) {
		t.Fatalf("expected original sample.ts to be removed when KeepVideo=false")
	}

	title := ffprobeQuery(t, info.FilePath, "-show_entries", "format_tags=title", "-of", "default=noprint_wrappers=1:nokey=1")
	if title != "Test Title" {
		t.Errorf("embedded title = %q, want %q", title, "Test Title")
	}

	disp := ffprobeQuery(t, info.FilePath, "-select_streams", "v:1", "-show_entries", "stream_disposition=attached_pic", "-of", "default=noprint_wrappers=1:nokey=1")
	if disp != "1" {
		t.Errorf("expected attached_pic disposition=1 on v:1, got %q", disp)
	}
}

func TestExtractAudioBestAndKeepVideoAndMP3(t *testing.T) {
	dir := t.TempDir()
	tsPath := makeSampleTS(t, dir)

	// Extract best (aac -> lossless .m4a copy) with KeepVideo=true.
	infoBest := &MediaInfo{FilePath: tsPath, Title: "BestAudio"}
	if err := RunPipeline(context.Background(), infoBest, common.DownloadOptions{
		ExtractAudio: true,
		AudioFormat:  "best",
		KeepVideo:    true,
	}); err != nil {
		t.Fatalf("ExtractAudio best failed: %v", err)
	}
	if filepath.Ext(infoBest.FilePath) != ".m4a" {
		t.Fatalf("expected .m4a for aac source with audio-format=best, got %s", infoBest.FilePath)
	}
	if _, err := os.Stat(tsPath); err != nil {
		t.Fatalf("expected original sample.ts kept with KeepVideo=true")
	}

	// Re-running m4a -> m4a in-place should succeed cleanly.
	if err := RunPipeline(context.Background(), infoBest, common.DownloadOptions{
		ExtractAudio: true,
		AudioFormat:  "m4a",
		KeepVideo:    false,
	}); err != nil {
		t.Fatalf("in-place ExtractAudio m4a failed: %v", err)
	}
	if _, err := os.Stat(infoBest.FilePath); err != nil {
		t.Fatalf("expected %s to still exist after in-place extract", infoBest.FilePath)
	}

	// Extract mp3.
	infoMP3 := &MediaInfo{FilePath: tsPath, Title: "MP3Audio"}
	if err := RunPipeline(context.Background(), infoMP3, common.DownloadOptions{
		ExtractAudio: true,
		AudioFormat:  "mp3",
		AudioQuality: "128k",
		KeepVideo:    true,
	}); err != nil {
		t.Fatalf("ExtractAudio mp3 failed: %v", err)
	}
	codec := ffprobeQuery(t, infoMP3.FilePath, "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1")
	if codec != "mp3" {
		t.Errorf("expected mp3 codec, got %q", codec)
	}
}

func TestRecodeVideoWebM(t *testing.T) {
	dir := t.TempDir()
	tsPath := makeSampleTS(t, dir)

	info := &MediaInfo{FilePath: tsPath, Title: "WebM"}
	if err := RunPipeline(context.Background(), info, common.DownloadOptions{
		RecodeVideo:  "webm",
		PostProcArgs: []string{"VideoConvertor:-deadline realtime -cpu-used 8"},
		KeepVideo:    true,
	}); err != nil {
		t.Fatalf("RecodeVideo webm failed: %v", err)
	}
	if filepath.Ext(info.FilePath) != ".webm" {
		t.Fatalf("expected .webm, got %s", info.FilePath)
	}
	codec := ffprobeQuery(t, info.FilePath, "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1")
	if codec != "vp9" {
		t.Errorf("expected vp9 codec, got %q", codec)
	}
}
