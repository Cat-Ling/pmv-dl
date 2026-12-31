package downloader

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func encryptAES128CBCPKCS7(t *testing.T, plain, key, iv []byte) []byte {
	t.Helper()
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

func makeTSSample(t *testing.T, dir, name, color string) []byte {
	t.Helper()
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	out := filepath.Join(dir, name)
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:s=320x240:d=1", color),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest",
		"-f", "mpegts", out,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg failed generating %s: %v\n%s", name, err, output)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func probeStreams(t *testing.T, path string) string {
	t.Helper()
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	out, err := exec.Command(ffprobeBin,
		"-v", "error",
		"-show_entries", "stream=codec_type,codec_name",
		"-of", "csv=p=0", path,
	).Output()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v", path, err)
	}
	return strings.TrimSpace(string(out))
}

func TestHLS_AES128_HTTPAndDataURI(t *testing.T) {
	dir := t.TempDir()
	seg := makeTSSample(t, dir, "seg.ts", "blue")
	key := []byte("0123456789abcdef")

	explicitIV := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	encExplicit := encryptAES128CBCPKCS7(t, seg, key, explicitIV)

	seqIV := make([]byte, aes.BlockSize)
	binary.BigEndian.PutUint64(seqIV[8:], 7)
	encImplicit := encryptAES128CBCPKCS7(t, seg, key, seqIV)

	dataURIKey := "data:application/octet-stream;base64," + base64.StdEncoding.EncodeToString(key)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/key.bin":
			_, _ = w.Write(key)
		case "/http_iv.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"/key.bin\",IV=0x000102030405060708090a0b0c0d0e0f\n#EXTINF:1.0,\n/enc1.ts\n#EXT-X-ENDLIST\n")
		case "/data_seq.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-KEY:METHOD=AES-128,URI=\"%s\"\n#EXTINF:1.0,\n/enc2.ts\n#EXT-X-ENDLIST\n", dataURIKey)
		case "/enc1.ts":
			_, _ = w.Write(encExplicit)
		case "/enc2.ts":
			_, _ = w.Write(encImplicit)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name string
		path string
		dl   string
	}{
		{"http_key_explicit_iv_native", "/http_iv.m3u8", "native"},
		{"data_key_seq_iv_native", "/data_seq.m3u8", "native"},
		{"http_key_explicit_iv_curl", "/http_iv.m3u8", "curl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dl != "native" {
				if _, err := exec.LookPath(tc.dl); err != nil {
					t.Skipf("%s not installed", tc.dl)
				}
			}
			out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
				Title:     tc.name,
				StreamURL: srv.URL + tc.path,
			}, common.DownloadOptions{
				OutputDir:  t.TempDir(),
				Threads:    2,
				Downloader: tc.dl,
			})
			if err != nil {
				t.Fatalf("DownloadVideo failed: %v", err)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, seg) {
				t.Fatalf("decrypted output mismatch: got %d bytes, want %d bytes", len(got), len(seg))
			}
		})
	}
}

func TestHLS_ByteRangeExplicitAndImplicit(t *testing.T) {
	dir := t.TempDir()
	seg1 := makeTSSample(t, dir, "b1.ts", "red")
	seg2 := makeTSSample(t, dir, "b2.ts", "green")
	combined := append(append([]byte(nil), seg1...), seg2...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/br.m3u8":
			// First segment has explicit @0; second omits @offset to test RFC 8216 continuation.
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:%d@0\n/all.ts\n#EXTINF:1.0,\n#EXT-X-BYTERANGE:%d\n/all.ts\n#EXT-X-ENDLIST\n", len(seg1), len(seg2))
		case "/all.ts":
			http.ServeContent(w, r, "all.ts", testModTime(), bytes.NewReader(combined))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "byterange",
		StreamURL: srv.URL + "/br.m3u8",
	}, common.DownloadOptions{OutputDir: t.TempDir(), Threads: 2})
	if err != nil {
		t.Fatalf("DownloadVideo byte-range failed: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, combined) {
		t.Fatalf("byte-range output mismatch: got %d, want %d", len(got), len(combined))
	}
}

func TestHLS_FMP4InitMap(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	cmd := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=purple:s=320x240:d=1",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest",
		"-hls_time", "1", "-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(dir, "seg_%d.m4s"),
		filepath.Join(dir, "index.m3u8"),
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fmp4 generation failed: %v\n%s", err, output)
	}

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "fmp4_clip",
		StreamURL: srv.URL + "/index.m3u8",
	}, common.DownloadOptions{OutputDir: t.TempDir(), Threads: 2})
	if err != nil {
		t.Fatalf("DownloadVideo fMP4 failed: %v", err)
	}
	if filepath.Ext(out) != ".mp4" {
		t.Fatalf("expected .mp4 for fMP4 HLS, got %s", out)
	}
	streams := probeStreams(t, out)
	if !strings.Contains(streams, "video") || !strings.Contains(streams, "audio") {
		t.Fatalf("expected video and audio streams in fMP4 output, got %q", streams)
	}
}

func TestHLS_SeparateAudioRendition(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	// Video-only TS + audio-only TS.
	if out, err := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=orange:s=320x240:d=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-an", "-f", "mpegts", filepath.Join(dir, "v0.ts"),
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg video-only failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=520:duration=1",
		"-c:a", "aac", "-vn", "-f", "mpegts", filepath.Join(dir, "a0.ts"),
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg audio-only failed: %v\n%s", err, out)
	}

	_ = os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte(`#EXTM3U
#EXT-X-VERSION:4
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",DEFAULT=YES,AUTOSELECT=YES,URI="audio.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=320x240,AUDIO="aud"
video.m3u8
`), 0644)
	_ = os.WriteFile(filepath.Join(dir, "video.m3u8"), []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nv0.ts\n#EXT-X-ENDLIST\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "audio.m3u8"), []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\na0.ts\n#EXT-X-ENDLIST\n"), 0644)

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	out, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "sep_audio",
		StreamURL: srv.URL + "/master.m3u8",
	}, common.DownloadOptions{OutputDir: t.TempDir(), Threads: 2})
	if err != nil {
		t.Fatalf("DownloadVideo separate audio failed: %v", err)
	}
	streams := probeStreams(t, out)
	if !strings.Contains(streams, "video") || !strings.Contains(streams, "audio") {
		t.Fatalf("expected muxed video+audio in %s, got %q", out, streams)
	}
}

func TestHLS_RejectsLivePlaylist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n")
	}))
	defer srv.Close()

	_, err := DownloadVideo(t.Context(), srv.Client(), &extractor.VideoResult{
		Title:     "live",
		StreamURL: srv.URL + "/live.m3u8",
	}, common.DownloadOptions{OutputDir: t.TempDir()})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "live") {
		t.Fatalf("expected live HLS rejection error, got %v", err)
	}
}
