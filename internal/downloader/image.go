package downloader

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

func DownloadImageFile(ctx context.Context, client *http.Client, imgURL string, referer string, destPath string) error {
	return downloadImageFileWithOpts(ctx, client, imgURL, referer, nil, destPath, nil, false, false)
}

func downloadImageFileWithOpts(ctx context.Context, client *http.Client, imgURL string, referer string, headers map[string]string, destPath string, limiter *common.RateLimiter, quiet bool, forceOverwrites bool) error {
	imgURL = strings.ReplaceAll(imgURL, "https://media.goonchan.org/", "https://test-media.goonchan.org/")

	if !forceOverwrites {
		info, err := os.Stat(destPath)
		if err == nil && !info.IsDir() && info.Size() > 0 {
			if !quiet {
				fmt.Fprintf(os.Stderr, "Already downloaded image: %s\n", destPath)
			}
			return nil
		}
	}

	waitTime := time.Second
	var lastErr error

	for attempt := 1; attempt <= common.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 1 {
			timer := time.NewTimer(waitTime)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
			waitTime *= 2
		}

		reqCtx, cancel := context.WithTimeout(ctx, common.DefaultTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, imgURL, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("User-Agent", common.UserAgent)
		if referer != "" && !strings.ContainsAny(referer, "\r\n") {
			req.Header.Set("Referer", referer)
			if origin := common.OriginFromURL(referer); origin != "" {
				req.Header.Set("Origin", origin)
			}
		}
		for k, v := range headers {
			if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
				continue
			}
			if v == "" {
				req.Header.Del(k)
			} else {
				req.Header.Set(k, v)
			}
		}

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}

		if resp.StatusCode != http.StatusOK {
			wait := common.RetryDelay(resp, waitTime)
			retry := common.ShouldRetryStatus(resp.StatusCode)
			statusErr := fmt.Errorf("HTTP %s for image %s", resp.Status, imgURL)
			resp.Body.Close()
			cancel()
			if !retry {
				return statusErr
			}
			lastErr = statusErr
			waitTime = wait
			continue
		}

		tmpPath := destPath + ".tmp"
		out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			resp.Body.Close()
			cancel()
			return err
		}

		reader := common.NewRateLimitedReader(reqCtx, resp.Body, limiter)
		written, copyErr := io.Copy(out, reader)
		syncErr := out.Sync()
		closeErr := out.Close()
		resp.Body.Close()
		cancel()

		if copyErr != nil || syncErr != nil || closeErr != nil {
			_ = os.Remove(tmpPath)
			if copyErr != nil {
				lastErr = copyErr
				continue
			}
			if syncErr != nil {
				return syncErr
			}
			return closeErr
		}

		if resp.ContentLength > 0 && !resp.Uncompressed && written != resp.ContentLength {
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("short image read: %d of %d bytes", written, resp.ContentLength)
			continue
		}

		if err := common.SafeReplaceFile(tmpPath, destPath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}

		if !quiet {
			fmt.Fprintf(os.Stderr, "Saved image: %s (%s)\n", filepath.Base(destPath), common.FormatBytes(uint64(written)))
		}
		return nil
	}

	return lastErr
}

func DownloadImage(ctx context.Context, client *http.Client, ir *extractor.ImageResult, opts common.DownloadOptions) error {
	if ir == nil {
		return fmt.Errorf("image result is nil")
	}
	if opts.ToStdout || opts.OutputDir == "-" {
		return fmt.Errorf("streaming images to stdout is not supported")
	}

	outDir := opts.OutputDir
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return fmt.Errorf("failed to create output directory %s: %w", outDir, err)
	}

	if len(ir.ImageURLs) == 0 {
		return fmt.Errorf("no image URLs provided for %s", ir.Title)
	}
	ir.Title = common.SanitizeFilename(ir.Title)

	workerCount := opts.Threads
	if workerCount < 1 {
		workerCount = 1
	} else if workerCount > common.MaxThreads {
		workerCount = common.MaxThreads
	}
	if len(ir.ImageURLs) < workerCount {
		workerCount = len(ir.ImageURLs)
	}

	limiter := common.NewRateLimiter(opts.RateLimit)
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading %d images for: %s\n", len(ir.ImageURLs), ir.Title)
	}

	jobs := make(chan int, len(ir.ImageURLs))
	for i := range ir.ImageURLs {
		jobs <- i
	}
	close(jobs)

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errChan := make(chan error, workerCount)
	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Go(func() {
			for i := range jobs {
				if dlCtx.Err() != nil {
					return
				}
				u := ir.ImageURLs[i]
				rawExt := common.DetermineExt(u, "webp")
				if !common.IsImageExtension(rawExt) {
					rawExt = "webp"
				}
				ext := common.SanitizeExtension(rawExt, "webp")

				var fileName string
				if len(ir.ImageURLs) == 1 {
					fileName = fmt.Sprintf("%s%s", ir.Title, ext)
				} else {
					fileName = fmt.Sprintf("%s_%d%s", ir.Title, i, ext)
				}
				dest := filepath.Join(outDir, fileName)

				if err := downloadImageFileWithOpts(dlCtx, client, u, ir.Referer, ir.Headers, dest, limiter, opts.Quiet, opts.ForceOverwrites); err != nil {
					select {
					case errChan <- err:
					default:
					}
					cancel()
					return
				}
			}
		})
	}

	wg.Wait()
	close(errChan)

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err, ok := <-errChan; ok && err != nil {
		return err
	}
	return nil
}
