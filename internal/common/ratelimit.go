package common

import (
	"context"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ParseRateLimit parses a yt-dlp/curl-style rate string into bytes per second.
// Empty string or "0" means unlimited (returns 0). Uses binary IEC units
// (K=1024, M=1024^2, G=1024^3) to match curl, wget, and FormatBytes.
func ParseRateLimit(spec string) (int64, error) {
	s := strings.TrimSpace(spec)
	if s == "" || s == "0" {
		return 0, nil
	}

	s = strings.TrimSuffix(s, "/s")
	s = strings.TrimSuffix(s, "/S")
	s = strings.TrimSpace(s)

	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("invalid rate limit %q: must be non-negative", spec)
	}

	split := 0
	for split < len(s) {
		c := s[split]
		if (c >= '0' && c <= '9') || c == '.' {
			split++
			continue
		}
		break
	}
	if split == 0 {
		return 0, fmt.Errorf("invalid rate limit %q: missing numeric value", spec)
	}

	val, err := strconv.ParseFloat(s[:split], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, fmt.Errorf("invalid rate limit %q: bad number", spec)
	}

	suffix := strings.ToLower(strings.TrimSpace(s[split:]))
	var mult float64
	switch suffix {
	case "", "b":
		mult = 1
	case "k", "kb", "kib":
		mult = 1024
	case "m", "mb", "mib":
		mult = 1024 * 1024
	case "g", "gb", "gib":
		mult = 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("invalid rate limit %q: unknown unit %q", spec, s[split:])
	}

	if val == 0 {
		return 0, nil
	}

	rate := val * mult
	if rate < 1 {
		return 1, nil
	}
	if rate > float64(math.MaxInt64) {
		return 0, fmt.Errorf("invalid rate limit %q: value overflows int64", spec)
	}
	return int64(math.Round(rate)), nil
}

// RateLimiter is a thread-safe, context-aware token bucket shared across workers
// so aggregate download throughput stays capped at bytesPerSec.
type RateLimiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

// NewRateLimiter creates a limiter capped at bytesPerSec.
// Values <= 0 return nil (unlimited).
func NewRateLimiter(bytesPerSec int64) *RateLimiter {
	if bytesPerSec <= 0 {
		return nil
	}
	r := float64(bytesPerSec)
	// Allow up to 1 second of burst capped at 64 KiB, with at least 1 byte.
	burst := math.Min(r, 64*1024)
	if burst < 1 {
		burst = 1
	}
	return &RateLimiter{
		rate:   r,
		burst:  burst,
		tokens: burst,
		last:   time.Now(),
	}
}

// Wait blocks until n tokens are available or ctx is cancelled.
func (rl *RateLimiter) Wait(ctx context.Context, n int) error {
	if rl == nil || n <= 0 {
		return nil
	}
	remaining := float64(n)
	for remaining > 0 {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}

		rl.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(rl.last).Seconds()
		if elapsed > 0 {
			rl.tokens = math.Min(rl.burst, rl.tokens+elapsed*rl.rate)
			rl.last = now
		}

		take := math.Min(remaining, rl.burst)
		if rl.tokens >= take {
			rl.tokens -= take
			remaining -= take
			rl.mu.Unlock()
			continue
		}

		deficit := take - rl.tokens
		rl.tokens -= take
		remaining -= take
		waitDur := time.Duration((deficit / rl.rate) * float64(time.Second))
		rl.mu.Unlock()

		if waitDur <= 0 {
			continue
		}
		if ctx == nil {
			time.Sleep(waitDur)
			continue
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return nil
}

// MaxChunkSize returns a read chunk size that keeps pacing smooth for the limiter's rate.
func (rl *RateLimiter) MaxChunkSize() int {
	if rl == nil {
		return 32 * 1024
	}
	// Target roughly 10-20 ticks per second, clamped to [256 B, 32 KiB].
	chunk := int(rl.rate / 10)
	if chunk < 256 {
		return 256
	}
	if chunk > 32*1024 {
		return 32 * 1024
	}
	return chunk
}

type rateLimitedReader struct {
	ctx   context.Context
	r     io.Reader
	rl    *RateLimiter
	chunk int
}

// NewRateLimitedReader wraps r so reads are throttled by rl.
// If rl is nil, r is returned unchanged.
func NewRateLimitedReader(ctx context.Context, r io.Reader, rl *RateLimiter) io.Reader {
	if rl == nil {
		return r
	}
	return &rateLimitedReader{
		ctx:   ctx,
		r:     r,
		rl:    rl,
		chunk: rl.MaxChunkSize(),
	}
}

func (r *rateLimitedReader) Read(p []byte) (int, error) {
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	n, err := r.r.Read(p)
	if n > 0 {
		if waitErr := r.rl.Wait(r.ctx, n); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}
