package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIBasics(t *testing.T) {
	var stdout, stderr bytes.Buffer

	if code := run(t.Context(), []string{"-h"}, &stdout, &stderr, nil); code != ExitOK {
		t.Fatalf("-h exit code = %d, want %d (stderr=%s)", code, ExitOK, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Usage: pmv-dl") {
		t.Errorf("expected usage in stdout, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"-v"}, &stdout, &stderr, nil); code != ExitOK {
		t.Fatalf("-v exit code = %d, want %d", code, ExitOK)
	}
	if !strings.HasPrefix(stdout.String(), "pmv-dl ") {
		t.Errorf("expected version in stdout, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"-list-extractors"}, &stdout, &stderr, nil); code != ExitOK {
		t.Fatalf("-list-extractors exit code = %d, want %d", code, ExitOK)
	}
	if !strings.Contains(stdout.String(), "generic") || !strings.Contains(stdout.String(), "pmvhaven") {
		t.Errorf("expected extractors list in stdout, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{}, &stdout, &stderr, nil); code != ExitUsage {
		t.Fatalf("no-args exit code = %d, want %d", code, ExitUsage)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"-no-images", "-images-only", "https://example.com/v.mp4"}, &stdout, &stderr, nil); code != ExitUsage {
		t.Fatalf("mutually exclusive flags exit code = %d, want %d", code, ExitUsage)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"-r", "badrate", "https://example.com/v.mp4"}, &stdout, &stderr, nil); code != ExitUsage {
		t.Fatalf("bad -r exit code = %d, want %d", code, ExitUsage)
	}
}

func TestCLIExitCodesAndQuiet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/one.mp4", "/two.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("mp4-" + r.URL.Path))
		case "/missing.mp4":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>no video here</body></html>"))
		}
	}))
	defer srv.Close()

	// Multiple URLs with flags after positional args.
	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	args := []string{
		srv.URL + "/one.mp4",
		srv.URL + "/two.mp4",
		"-o", outDir,
		"-q",
		"-r", "5M",
		"-header", "X-Test: 1",
		"-no-playlist",
		"-yes-playlist",
	}
	if code := run(t.Context(), args, &stdout, &stderr, srv.Client()); code != ExitOK {
		t.Fatalf("run failed with code %d: stderr=%s", code, stderr.String())
	}
	for _, name := range []string{"one.mp4", "two.mp4"} {
		data, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("expected downloaded file %s: %v", name, err)
		}
		if !strings.HasPrefix(string(data), "mp4-/") {
			t.Errorf("unexpected content in %s: %q", name, data)
		}
	}

	// Extraction failure -> ExitExtraction (3).
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"-o", t.TempDir(), srv.URL + "/empty"}, &stdout, &stderr, srv.Client()); code != ExitExtraction {
		t.Fatalf("empty page exit code = %d, want %d (stderr=%s)", code, ExitExtraction, stderr.String())
	}

	// Missing external dependency -> ExitDependency (4).
	stdout.Reset()
	stderr.Reset()
	t.Setenv("PATH", t.TempDir())
	if code := run(t.Context(), []string{"-o", t.TempDir(), "-downloader", "aria2c", srv.URL + "/one.mp4"}, &stdout, &stderr, srv.Client()); code != ExitDependency {
		t.Fatalf("missing aria2c exit code = %d, want %d (stderr=%s)", code, ExitDependency, stderr.String())
	}

	// Partial multi-URL batch -> ExitPartial (5).
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"-o", t.TempDir(), srv.URL + "/one.mp4", srv.URL + "/missing.mp4"}, &stdout, &stderr, srv.Client()); code != ExitPartial {
		t.Fatalf("partial batch exit code = %d, want %d (stderr=%s)", code, ExitPartial, stderr.String())
	}

	// Default output directory is current working directory, not ./downloads.
	cwd := t.TempDir()
	t.Chdir(cwd)
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{srv.URL + "/one.mp4"}, &stdout, &stderr, srv.Client()); code != ExitOK {
		t.Fatalf("default output dir run failed with code %d: stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(cwd, "one.mp4")); err != nil {
		t.Fatalf("expected one.mp4 in cwd %s: %v", cwd, err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "downloads")); !os.IsNotExist(err) {
		t.Fatalf("did not expect downloads directory to be created in cwd %s", cwd)
	}
}
