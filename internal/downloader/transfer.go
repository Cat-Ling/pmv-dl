package downloader

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"pmv-dl/internal/common"
)

const segmentIdleTimeout = 60 * time.Second

type idleTimeoutReader struct {
	r        io.Reader
	cancel   context.CancelFunc
	timeout  time.Duration
	timer    *time.Timer
	stopped  atomic.Bool
	timedOut atomic.Bool
}

func newIdleTimeoutReader(r io.Reader, cancel context.CancelFunc, timeout time.Duration) *idleTimeoutReader {
	itr := &idleTimeoutReader{
		r:       r,
		cancel:  cancel,
		timeout: timeout,
	}
	itr.timer = time.AfterFunc(timeout, func() {
		if !itr.stopped.Load() {
			itr.timedOut.Store(true)
			cancel()
		}
	})
	return itr
}

func (itr *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := itr.r.Read(p)
	if n > 0 && !itr.stopped.Load() {
		itr.timer.Reset(itr.timeout)
	}
	return n, err
}

func (itr *idleTimeoutReader) Stop() {
	if itr.stopped.CompareAndSwap(false, true) {
		itr.timer.Stop()
	}
}

func (itr *idleTimeoutReader) TimedOut() bool {
	return itr.timedOut.Load()
}

type speedSample struct {
	at    time.Time
	bytes uint64
}

// speedTracker computes a smoothed bytes/sec rate over a sliding window.
// Intended for single-goroutine use inside a progress ticker.
type speedTracker struct {
	window  time.Duration
	samples []speedSample
}

func newSpeedTracker(window time.Duration) *speedTracker {
	if window <= 0 {
		window = 2 * time.Second
	}
	return &speedTracker{window: window}
}

func (st *speedTracker) Add(now time.Time, totalBytes uint64) float64 {
	if len(st.samples) > 0 && totalBytes < st.samples[len(st.samples)-1].bytes {
		st.samples = st.samples[:0]
		st.samples = append(st.samples, speedSample{at: now, bytes: totalBytes})
		return 0
	}
	st.samples = append(st.samples, speedSample{at: now, bytes: totalBytes})

	cutoff := now.Add(-st.window)
	pruneIdx := 0
	for pruneIdx+1 < len(st.samples) && st.samples[pruneIdx+1].at.Before(cutoff) {
		pruneIdx++
	}
	if pruneIdx > 0 {
		st.samples = append(st.samples[:0], st.samples[pruneIdx:]...)
	}

	oldest := st.samples[0]
	dt := now.Sub(oldest.at).Seconds()
	if dt <= 0 || totalBytes <= oldest.bytes {
		return 0
	}
	return float64(totalBytes-oldest.bytes) / dt
}

type inFlightSlot struct {
	downloaded uint64
	total      atomic.Int64
}

func (s *inFlightSlot) Reset() {
	atomic.StoreUint64(&s.downloaded, 0)
	s.total.Store(0)
}

type segmentProgress struct {
	totalSegments   int
	completedChunks atomic.Int32
	activeWorkers   atomic.Int32
	completedBytes  atomic.Uint64

	mu               sync.Mutex
	inFlightNative   map[int]*inFlightSlot
	inFlightExternal map[string]struct{}
}

func newSegmentProgress(totalSegments int) *segmentProgress {
	return &segmentProgress{
		totalSegments:    totalSegments,
		inFlightNative:   make(map[int]*inFlightSlot),
		inFlightExternal: make(map[string]struct{}),
	}
}

func (p *segmentProgress) AddPreCompleted(bytes int64) {
	p.completedChunks.Add(1)
	if bytes > 0 {
		p.completedBytes.Add(uint64(bytes))
	}
}

func (p *segmentProgress) BeginNative(segIdx int) *inFlightSlot {
	slot := &inFlightSlot{}
	p.mu.Lock()
	p.inFlightNative[segIdx] = slot
	p.mu.Unlock()
	return slot
}

func (p *segmentProgress) AbortNative(segIdx int) {
	p.mu.Lock()
	delete(p.inFlightNative, segIdx)
	p.mu.Unlock()
}

func (p *segmentProgress) FinishNative(segIdx int, tmpPath, dstPath string, finalBytes int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if tmpPath != "" {
		if err := os.Rename(tmpPath, dstPath); err != nil {
			delete(p.inFlightNative, segIdx)
			return err
		}
	}
	delete(p.inFlightNative, segIdx)
	if finalBytes > 0 {
		p.completedBytes.Add(uint64(finalBytes))
	}
	p.completedChunks.Add(1)
	return nil
}

func (p *segmentProgress) BeginExternal(tmpPath string) {
	p.mu.Lock()
	p.inFlightExternal[tmpPath] = struct{}{}
	p.mu.Unlock()
}

func (p *segmentProgress) AbortExternal(tmpPath string) {
	p.mu.Lock()
	delete(p.inFlightExternal, tmpPath)
	p.mu.Unlock()
}

func (p *segmentProgress) FinishExternal(tmpPath, dstPath string, finalBytes int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := os.Rename(tmpPath, dstPath); err != nil {
		delete(p.inFlightExternal, tmpPath)
		return err
	}
	delete(p.inFlightExternal, tmpPath)
	if finalBytes > 0 {
		p.completedBytes.Add(uint64(finalBytes))
	}
	p.completedChunks.Add(1)
	return nil
}

func (p *segmentProgress) Snapshot() (totalBytes uint64, percent float64, completed int32, workers int32) {
	p.mu.Lock()
	totalBytes = p.completedBytes.Load()
	var frac float64
	for _, slot := range p.inFlightNative {
		d := atomic.LoadUint64(&slot.downloaded)
		totalBytes += d
		if tot := slot.total.Load(); tot > 0 && d > 0 {
			f := min(float64(d)/float64(tot), 0.99)
			frac += f
		}
	}
	for tmpPath := range p.inFlightExternal {
		if st, err := os.Stat(tmpPath); err == nil && !st.IsDir() && st.Size() > 0 {
			totalBytes += uint64(st.Size())
		}
	}
	completed = p.completedChunks.Load()
	p.mu.Unlock()

	workers = p.activeWorkers.Load()
	if p.totalSegments > 0 {
		percent = (float64(completed) + frac) / float64(p.totalSegments) * 100
		percent = min(max(percent, 0), 100)
	}
	return totalBytes, percent, completed, workers
}

func (p *segmentProgress) StartUI(useANSI bool) func() {
	if !useANSI {
		return func() {}
	}
	uiCtx, uiCancel := context.WithCancel(context.Background())
	var uiWg sync.WaitGroup
	uiWg.Go(func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()

		tracker := newSpeedTracker(2 * time.Second)
		now := time.Now()
		initBytes, _, _, _ := p.Snapshot()
		tracker.Add(now, initBytes)

		for {
			select {
			case <-uiCtx.Done():
				return
			case t := <-ticker.C:
				currentBytes, percent, completed, workers := p.Snapshot()
				speed := tracker.Add(t, currentBytes)
				fmt.Fprintf(os.Stderr, "\r\033[K[%s] %.1f%% (%d/%d parts) | %s | %s/s | Workers: %d",
					common.FormatProgressBar(percent, 20),
					percent, completed, p.totalSegments,
					common.FormatBytes(currentBytes),
					common.FormatBytes(uint64(speed)),
					workers,
				)
			}
		}
	})
	return func() {
		uiCancel()
		uiWg.Wait()
	}
}

func downloadSegmentToFileAttempt(
	ctx context.Context,
	client *http.Client,
	targetURL *url.URL,
	referer string,
	headers map[string]string,
	br *HLSByteRange,
	limiter *common.RateLimiter,
	tmpPath string,
	slot *inFlightSlot,
) (retryable bool, retryWait time.Duration, err error) {
	if slot != nil {
		slot.Reset()
	}

	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return false, 0, err
	}
	applyMediaHeaders(req, referer, headers)
	req.Header.Set("Accept-Encoding", "identity")
	if br != nil && br.Limit > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Limit-1))
	}

	resp, err := client.Do(req)
	if err != nil {
		return ctx.Err() == nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		wait := common.RetryDelay(resp, 0)
		retry := common.ShouldRetryStatus(resp.StatusCode)
		return retry, wait, fmt.Errorf("HTTP %s", resp.Status)
	}

	itr := newIdleTimeoutReader(resp.Body, reqCancel, segmentIdleTimeout)
	defer itr.Stop()

	var reader io.Reader = itr
	if limiter != nil {
		reader = common.NewRateLimitedReader(reqCtx, reader, limiter)
	}
	if slot != nil {
		reader = &progressReader{Reader: reader, counter: &slot.downloaded}
	}

	// Server ignored Range header and returned 200 OK: skip Offset bytes, then stream Limit bytes.
	if br != nil && br.Limit > 0 && resp.StatusCode == http.StatusOK {
		if br.Limit > common.MaxSegmentBytes {
			return false, 0, fmt.Errorf("segment exceeded maximum size of %d bytes", common.MaxSegmentBytes)
		}
		if slot != nil {
			slot.total.Store(br.Offset + br.Limit)
		}
		out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			return true, 0, err
		}
		if br.Offset > 0 {
			if _, err := io.CopyN(io.Discard, reader, br.Offset); err != nil {
				_ = out.Close()
				_ = os.Remove(tmpPath)
				itr.Stop()
				if itr.TimedOut() && ctx.Err() == nil {
					return true, 0, fmt.Errorf("segment stalled for %s", segmentIdleTimeout)
				}
				return ctx.Err() == nil, 0, fmt.Errorf("short full response for byte range offset: %w", err)
			}
		}
		written, copyErr := io.CopyN(out, reader, br.Limit)
		syncErr := out.Sync()
		closeErr := out.Close()
		itr.Stop()
		if copyErr != nil || syncErr != nil || closeErr != nil || written != br.Limit {
			_ = os.Remove(tmpPath)
			if itr.TimedOut() && ctx.Err() == nil {
				return true, 0, fmt.Errorf("segment stalled for %s", segmentIdleTimeout)
			}
			if copyErr != nil {
				return ctx.Err() == nil, 0, fmt.Errorf("short full response for byte range: %w", copyErr)
			}
			if syncErr != nil {
				return true, 0, syncErr
			}
			if closeErr != nil {
				return true, 0, closeErr
			}
			return ctx.Err() == nil, 0, fmt.Errorf("incomplete byte-range read (%d of %d bytes)", written, br.Limit)
		}
		return false, 0, nil
	}

	var expected int64
	if br != nil && br.Limit > 0 {
		expected = br.Limit
	} else if resp.ContentLength > 0 && !resp.Uncompressed {
		expected = resp.ContentLength
	}
	if slot != nil && expected > 0 {
		slot.total.Store(expected)
	}

	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return true, 0, err
	}
	limited := io.LimitReader(reader, common.MaxSegmentBytes+1)
	written, copyErr := io.Copy(out, limited)
	syncErr := out.Sync()
	closeErr := out.Close()
	itr.Stop()

	if copyErr != nil {
		_ = os.Remove(tmpPath)
		if itr.TimedOut() && ctx.Err() == nil {
			return true, 0, fmt.Errorf("segment stalled for %s", segmentIdleTimeout)
		}
		return ctx.Err() == nil, 0, copyErr
	}
	if syncErr != nil {
		_ = os.Remove(tmpPath)
		return true, 0, syncErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return true, 0, closeErr
	}
	if written > common.MaxSegmentBytes {
		_ = os.Remove(tmpPath)
		return false, 0, fmt.Errorf("segment exceeded maximum size of %d bytes", common.MaxSegmentBytes)
	}
	if br != nil && br.Limit > 0 && written != br.Limit {
		_ = os.Remove(tmpPath)
		return ctx.Err() == nil, 0, fmt.Errorf("incomplete byte-range read (%d of %d bytes)", written, br.Limit)
	}
	if br == nil && resp.ContentLength > 0 && !resp.Uncompressed && written != resp.ContentLength {
		_ = os.Remove(tmpPath)
		return ctx.Err() == nil, 0, fmt.Errorf("incomplete segment read (%d of %d bytes)", written, resp.ContentLength)
	}
	return false, 0, nil
}

func fetchBytesWithRangeRetry(ctx context.Context, client *http.Client, targetURL *url.URL, referer string, headers map[string]string, br *HLSByteRange, limiter *common.RateLimiter) ([]byte, error) {
	return fetchBytesWithRangeRetryProgress(ctx, client, targetURL, referer, headers, br, limiter, nil)
}

func fetchBytesWithRangeRetryProgress(ctx context.Context, client *http.Client, targetURL *url.URL, referer string, headers map[string]string, br *HLSByteRange, limiter *common.RateLimiter, slot *inFlightSlot) ([]byte, error) {
	waitTime := 2 * time.Second
	var lastErr error

	for attempt := 1; attempt <= common.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt > 1 {
			timer := time.NewTimer(waitTime)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
			waitTime *= 2
		}

		if slot != nil {
			slot.Reset()
		}

		reqCtx, cancel := context.WithCancel(ctx)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL.String(), nil)
		if err != nil {
			cancel()
			return nil, err
		}
		applyMediaHeaders(req, referer, headers)
		req.Header.Set("Accept-Encoding", "identity")
		if br != nil && br.Limit > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Limit-1))
		}

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			wait := common.RetryDelay(resp, waitTime)
			retry := common.ShouldRetryStatus(resp.StatusCode)
			statusErr := fmt.Errorf("HTTP %s", resp.Status)
			resp.Body.Close()
			cancel()
			if !retry {
				return nil, statusErr
			}
			lastErr = statusErr
			waitTime = wait
			continue
		}

		if slot != nil {
			if br != nil && br.Limit > 0 && resp.StatusCode == http.StatusOK {
				slot.total.Store(br.Offset + br.Limit)
			} else if br != nil && br.Limit > 0 {
				slot.total.Store(br.Limit)
			} else if resp.ContentLength > 0 && !resp.Uncompressed {
				slot.total.Store(resp.ContentLength)
			}
		}

		itr := newIdleTimeoutReader(resp.Body, cancel, segmentIdleTimeout)
		var reader io.Reader = io.LimitReader(itr, common.MaxSegmentBytes+1)
		if limiter != nil {
			reader = common.NewRateLimitedReader(reqCtx, reader, limiter)
		}
		if slot != nil {
			reader = &progressReader{Reader: reader, counter: &slot.downloaded}
		}
		data, err := io.ReadAll(reader)
		itr.Stop()
		resp.Body.Close()
		cancel()
		if err != nil {
			if itr.TimedOut() && ctx.Err() == nil {
				lastErr = fmt.Errorf("segment stalled for %s", segmentIdleTimeout)
				continue
			}
			lastErr = err
			continue
		}
		if int64(len(data)) > common.MaxSegmentBytes {
			return nil, fmt.Errorf("segment exceeded maximum size of %d bytes", common.MaxSegmentBytes)
		}
		if br != nil && br.Limit > 0 && resp.StatusCode == http.StatusOK {
			end := br.Offset + br.Limit
			if int64(len(data)) < end {
				lastErr = fmt.Errorf("short full response for byte range (%d < %d)", len(data), end)
				continue
			}
			data = data[br.Offset:end]
		}
		if br != nil && br.Limit > 0 && int64(len(data)) != br.Limit {
			lastErr = fmt.Errorf("incomplete byte-range read (%d of %d bytes)", len(data), br.Limit)
			continue
		}
		return data, nil
	}
	return nil, lastErr
}
