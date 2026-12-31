package downloader

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHLS_LiveProgressUpdatesMidSegment(t *testing.T) {
	const (
		segSize   = 128 * 1024
		chunkSize = 16 * 1024
	)
	payload := make([]byte, segSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", segSize))
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for off := 0; off < segSize; off += chunkSize {
			_, _ = w.Write(payload[off : off+chunkSize])
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(30 * time.Millisecond)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL + "/seg0.ts")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	tmpPath := filepath.Join(dir, "00000.ts.tmp")
	dstPath := filepath.Join(dir, "00000.ts")

	prog := newSegmentProgress(2)
	slot := prog.BeginNative(0)
	done := make(chan error, 1)
	go func() {
		_, _, err := downloadSegmentToFileAttempt(t.Context(), srv.Client(), u, "", nil, nil, nil, tmpPath, slot)
		done <- err
	}()

	sawMidProgress := false
	deadline := time.After(2 * time.Second)
	for !sawMidProgress {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("downloadSegmentToFileAttempt failed: %v", err)
			}
			t.Fatal("download completed before mid-segment progress was observed")
		case <-deadline:
			t.Fatal("timed out waiting for mid-segment progress")
		case <-time.After(15 * time.Millisecond):
			totalBytes, pct, completed, _ := prog.Snapshot()
			if totalBytes > 0 && completed == 0 && pct > 0 && pct < 50 {
				sawMidProgress = true
			}
		}
	}

	if err := <-done; err != nil {
		t.Fatalf("downloadSegmentToFileAttempt failed: %v", err)
	}
	if err := prog.FinishNative(0, tmpPath, dstPath, segSize); err != nil {
		t.Fatalf("FinishNative failed: %v", err)
	}

	totalBytes, pct, completed, _ := prog.Snapshot()
	if completed != 1 || totalBytes != segSize || pct != 50 {
		t.Fatalf("unexpected post-finish snapshot: bytes=%d pct=%.1f completed=%d", totalBytes, pct, completed)
	}
}

func TestSegmentProgress_ExternalInFlightAndFinish(t *testing.T) {
	dir := t.TempDir()
	tmpPath := filepath.Join(dir, "00000.ts.tmp")
	dstPath := filepath.Join(dir, "00000.ts")

	prog := newSegmentProgress(2)
	prog.BeginExternal(tmpPath)

	if err := os.WriteFile(tmpPath, make([]byte, 4096), 0644); err != nil {
		t.Fatal(err)
	}
	bytes1, _, comp1, _ := prog.Snapshot()
	if bytes1 != 4096 || comp1 != 0 {
		t.Fatalf("expected 4096 bytes and 0 completed, got bytes=%d completed=%d", bytes1, comp1)
	}

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 4096)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	bytes2, _, comp2, _ := prog.Snapshot()
	if bytes2 != 8192 || comp2 != 0 {
		t.Fatalf("expected 8192 bytes and 0 completed, got bytes=%d completed=%d", bytes2, comp2)
	}

	if err := prog.FinishExternal(tmpPath, dstPath, 8192); err != nil {
		t.Fatalf("FinishExternal failed: %v", err)
	}
	bytes3, pct3, comp3, _ := prog.Snapshot()
	if bytes3 != 8192 || comp3 != 1 || pct3 != 50 {
		t.Fatalf("expected 8192 bytes, 50%%, 1 completed after finish; got bytes=%d pct=%.1f completed=%d", bytes3, pct3, comp3)
	}
}

func TestIdleTimeoutReader_ResetsAndStalls(t *testing.T) {
	// Trickling reader sending chunks every 40ms with a 120ms idle timeout must succeed over 240ms.
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	itr := newIdleTimeoutReader(pr, cancel, 120*time.Millisecond)
	go func() {
		defer pw.Close()
		for range 6 {
			time.Sleep(40 * time.Millisecond)
			if _, err := pw.Write([]byte("abcd")); err != nil {
				return
			}
		}
	}()

	got, err := io.ReadAll(itr)
	itr.Stop()
	if err != nil {
		t.Fatalf("trickling read failed: %v (timedOut=%v)", err, itr.TimedOut())
	}
	if len(got) != 24 || itr.TimedOut() || ctx.Err() != nil {
		t.Fatalf("unexpected trickling result: len=%d timedOut=%v ctxErr=%v", len(got), itr.TimedOut(), ctx.Err())
	}

	// Stalled reader must trip idle timeout.
	pr2, pw2 := io.Pipe()
	defer pw2.Close()
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	itr2 := newIdleTimeoutReader(pr2, cancel2, 80*time.Millisecond)
	defer itr2.Stop()

	go func() {
		<-ctx2.Done()
		_ = pr2.CloseWithError(ctx2.Err())
	}()

	buf := make([]byte, 16)
	_, err = itr2.Read(buf)
	if err == nil || !itr2.TimedOut() {
		t.Fatalf("expected idle timeout error, got err=%v timedOut=%v", err, itr2.TimedOut())
	}
}

func TestSpeedTracker_WindowAndDrop(t *testing.T) {
	st := newSpeedTracker(2 * time.Second)
	t0 := time.Now()

	if r := st.Add(t0, 0); r != 0 {
		t.Fatalf("expected 0 initial speed, got %v", r)
	}
	// 1000 bytes in 1s -> 1000 B/s.
	r1 := st.Add(t0.Add(1*time.Second), 1000)
	if r1 < 999 || r1 > 1001 {
		t.Fatalf("expected ~1000 B/s, got %v", r1)
	}
	// Empty 250ms tick still reports smoothed non-zero rate from window.
	r2 := st.Add(t0.Add(1250*time.Millisecond), 1000)
	if r2 <= 0 {
		t.Fatalf("expected positive smoothed speed on empty tick, got %v", r2)
	}
	// Byte rollback resets window and reports 0.
	r3 := st.Add(t0.Add(1500*time.Millisecond), 200)
	if r3 != 0 {
		t.Fatalf("expected 0 after byte rollback, got %v", r3)
	}
}
