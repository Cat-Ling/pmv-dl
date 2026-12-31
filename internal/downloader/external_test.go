package downloader

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func TestSelectDownloader(t *testing.T) {
	tests := []struct {
		protocol string
		spec     string
		want     string
	}{
		{"m3u8", "", "native"},
		{"http", "", "native"},
		{"m3u8", "ffmpeg", "ffmpeg"},
		{"http", "aria2c", "aria2c"},
		{"m3u8", "m3u8:native,http:aria2c", "native"},
		{"http", "m3u8:native,http:aria2c", "aria2c"},
		{"https", "m3u8:native,http:aria2c", "aria2c"},
		{"m3u8", "dash,m3u8:ffmpeg,default:aria2c", "ffmpeg"},
		{"http", "dash,m3u8:ffmpeg,default:aria2c", "aria2c"},
		{"ftp", "dash,m3u8:ffmpeg,default:aria2c", "aria2c"},
	}

	for _, tt := range tests {
		got := SelectDownloader(tt.protocol, tt.spec)
		if got != tt.want {
			t.Errorf("SelectDownloader(%q, %q) = %q; want %q", tt.protocol, tt.spec, got, tt.want)
		}
	}
}

func TestParseDownloaderArgs(t *testing.T) {
	tests := []struct {
		specs []string
		want  map[string][]string
	}{
		{[]string{""}, map[string][]string{}},
		{[]string{"-loglevel warning"}, map[string][]string{"default": {"-loglevel", "warning"}}},
		{[]string{"ffmpeg:-loglevel warning -stats"}, map[string][]string{"ffmpeg": {"-loglevel", "warning", "-stats"}}},
		{[]string{"aria2c:-j8 -s8"}, map[string][]string{"aria2c": {"-j8", "-s8"}}},
		{[]string{"--proxy http://127.0.0.1:8080"}, map[string][]string{"default": {"--proxy", "http://127.0.0.1:8080"}}},
		{[]string{`curl:-A "My Agent" --limit-rate 500k`}, map[string][]string{"curl": {"-A", "My Agent", "--limit-rate", "500k"}}},
		{[]string{"curl:--limit-rate 200k", "curl:--retry 2"}, map[string][]string{"curl": {"--limit-rate", "200k", "--retry", "2"}}},
		{[]string{"ffmpeg_i:-reconnect 1", "ffmpeg_o:-movflags +faststart"}, map[string][]string{"ffmpeg_i": {"-reconnect", "1"}, "ffmpeg_o": {"-movflags", "+faststart"}}},
	}

	for _, tt := range tests {
		got := ParseDownloaderArgs(tt.specs...)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ParseDownloaderArgs(%v) = %#v; want %#v", tt.specs, got, tt.want)
		}
	}
}

func makeTestHLSFixture(t *testing.T) (*httptest.Server, []byte, []byte) {
	t.Helper()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}

	dir := t.TempDir()
	genTS := func(name, size string) []byte {
		out := filepath.Join(dir, name)
		cmd := exec.Command(ffmpegBin,
			"-y", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", fmt.Sprintf("color=c=blue:s=%s:d=1", size),
			"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-shortest",
			"-f", "mpegts", out,
		)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg failed generating %s: %v\n%s", name, err, output)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	seg720 := genTS("720p.ts", "1280x720")
	seg360 := genTS("360p.ts", "640x360")

	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=2928000,RESOLUTION=1280x720
720p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=896000,RESOLUTION=640x360
360p.m3u8
`)
	})
	mux.HandleFunc("/720p.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n720p_0.ts\n#EXTINF:1.0,\n720p_1.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/360p.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n360p_0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/720p_0.ts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(seg720)
	})
	mux.HandleFunc("/720p_1.ts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(seg720)
	})
	mux.HandleFunc("/360p_0.ts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(seg360)
	})
	mux.HandleFunc("/direct.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(seg360)
	})
	mux.HandleFunc("/missing.mp4", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, seg720, seg360
}

func assertNoHiddenPartsDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), "_parts") {
			t.Errorf("leftover hidden parts directory: %s", e.Name())
		}
	}
}

func probeWidthHeight(t *testing.T, path string) string {
	t.Helper()
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		return ""
	}
	out, err := exec.Command(ffprobeBin,
		"-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height",
		"-of", "csv=s=x:p=0", path,
	).Output()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v", path, err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	return ""
}

func TestIssue1_HLSAllDownloaders(t *testing.T) {
	srv, seg720, _ := makeTestHLSFixture(t)

	downloaders := []struct {
		name string
		bin  string
		args []string
	}{
		{"native", "", nil},
		{"curl", "curl", []string{"curl:--limit-rate 5M"}},
		{"wget", "wget", []string{"wget:--limit-rate=5M"}},
		{"aria2c", "aria2c", []string{"aria2c:--max-download-limit=5M"}},
		{"ffmpeg", "ffmpeg", nil},
	}

	for _, dl := range downloaders {
		t.Run(dl.name, func(t *testing.T) {
			if dl.bin != "" {
				if _, err := exec.LookPath(dl.bin); err != nil {
					t.Skipf("%s not installed", dl.bin)
				}
			}
			outDir := t.TempDir()
			vr := &extractor.VideoResult{
				Title:     "issue1_" + dl.name,
				PageURL:   srv.URL + "/watch",
				StreamURL: srv.URL + "/master.m3u8",
				Referer:   srv.URL + "/",
			}
			opts := common.DownloadOptions{
				OutputDir:      outDir,
				Quality:        "720",
				Threads:        2,
				Downloader:     dl.name,
				DownloaderArgs: dl.args,
			}

			outPath, err := DownloadVideo(context.Background(), srv.Client(), vr, opts)
			if err != nil {
				t.Fatalf("DownloadVideo(%s) failed: %v", dl.name, err)
			}
			data, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatalf("failed to read output %s: %v", outPath, err)
			}
			if bytes.HasPrefix(bytes.TrimSpace(data), []byte("#EXTM3U")) {
				t.Fatalf("%s wrote raw M3U8 playlist instead of video media!", dl.name)
			}
			if dl.name != "ffmpeg" {
				want := append(append([]byte(nil), seg720...), seg720...)
				if !bytes.Equal(data, want) {
					t.Fatalf("%s output mismatch: got %d bytes, want %d bytes", dl.name, len(data), len(want))
				}
			}
			if dims := probeWidthHeight(t, outPath); dims != "" && dims != "1280x720" {
				t.Fatalf("%s selected wrong quality: got %s, want 1280x720", dl.name, dims)
			}
			assertNoHiddenPartsDir(t, outDir)
		})
	}
}

func TestExternalDownloadersFailOnHTTP404(t *testing.T) {
	srv, _, _ := makeTestHLSFixture(t)
	for _, dl := range []struct {
		name string
		bin  string
	}{
		{"curl", "curl"},
		{"wget", "wget"},
	} {
		t.Run(dl.name, func(t *testing.T) {
			if _, err := exec.LookPath(dl.bin); err != nil {
				t.Skipf("%s not installed", dl.bin)
			}
			outDir := t.TempDir()
			vr := &extractor.VideoResult{
				Title:     "missing_" + dl.name,
				StreamURL: srv.URL + "/missing.mp4",
			}
			_, err := DownloadVideo(context.Background(), srv.Client(), vr, common.DownloadOptions{
				OutputDir:  outDir,
				Downloader: dl.name,
			})
			if err == nil {
				t.Fatalf("expected %s to fail on HTTP 404", dl.name)
			}
			entries, _ := os.ReadDir(outDir)
			if len(entries) != 0 {
				t.Fatalf("expected no leftover files after 404 with %s, got %v", dl.name, entries)
			}
		})
	}
}

func TestHLSStdoutPipingCleanBytes(t *testing.T) {
	srv, seg720, _ := makeTestHLSFixture(t)
	want := append(append([]byte(nil), seg720...), seg720...)

	for _, dl := range []string{"native", "curl", "wget"} {
		t.Run(dl, func(t *testing.T) {
			if dl != "native" {
				if _, err := exec.LookPath(dl); err != nil {
					t.Skipf("%s not installed", dl)
				}
			}

			origStdout := os.Stdout
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout = w

			done := make(chan []byte, 1)
			go func() {
				b, _ := io.ReadAll(r)
				done <- b
			}()

			vr := &extractor.VideoResult{
				Title:     "pipe_" + dl,
				StreamURL: srv.URL + "/master.m3u8",
			}
			path, dlErr := DownloadVideo(context.Background(), srv.Client(), vr, common.DownloadOptions{
				OutputDir:  "-",
				Quality:    "720",
				Downloader: dl,
				ToStdout:   true,
			})
			_ = w.Close()
			os.Stdout = origStdout
			got := <-done
			_ = r.Close()

			if dlErr != nil {
				t.Fatalf("stdout piping with %s failed: %v", dl, dlErr)
			}
			if path != "-" {
				t.Fatalf("expected '-', got %q", path)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s stdout bytes mismatch: got %d bytes, want %d bytes", dl, len(got), len(want))
			}
		})
	}
}

func TestNativeRateLimitDirectDownload(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 128*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	outDir := t.TempDir()
	start := time.Now()
	_, err := DownloadVideo(context.Background(), srv.Client(), &extractor.VideoResult{
		Title:     "rated",
		StreamURL: srv.URL + "/video.mp4",
	}, common.DownloadOptions{
		OutputDir: outDir,
		RateLimit: 100 * 1024, // 100 KiB/s -> 128 KiB (64 KiB burst + 64 KiB) takes ~0.64s
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("rate-limited download failed: %v", err)
	}
	if elapsed < 350*time.Millisecond {
		t.Errorf("expected native rate limit to throttle download (>=350ms), took %v", elapsed)
	}
}
