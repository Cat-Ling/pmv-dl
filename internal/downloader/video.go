package downloader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grafov/m3u8"
	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

type progressReader struct {
	io.Reader
	counter *uint64
}

func (pr *progressReader) Read(p []byte) (n int, err error) {
	n, err = pr.Reader.Read(p)
	if n > 0 {
		atomic.AddUint64(pr.counter, uint64(n))
	}
	return
}

func isValidDownloaderName(ed string) bool {
	switch ed {
	case "", "native", "ffmpeg", "aria2c", "curl", "wget":
		return true
	default:
		return false
	}
}

func externalArgsFor(argsMap map[string][]string, ed string) (inputArgs, extraArgs []string) {
	if ed == "ffmpeg" {
		inputArgs = argsMap["ffmpeg_i"]
		if len(argsMap["ffmpeg_o"]) > 0 {
			extraArgs = append(extraArgs, argsMap["ffmpeg_o"]...)
		}
		if len(argsMap["ffmpeg"]) > 0 {
			extraArgs = append(extraArgs, argsMap["ffmpeg"]...)
		}
		if len(extraArgs) == 0 && len(inputArgs) == 0 {
			extraArgs = argsMap["default"]
		}
		return inputArgs, extraArgs
	}
	extraArgs = argsMap[ed]
	if len(extraArgs) == 0 {
		extraArgs = argsMap["default"]
	}
	return nil, extraArgs
}

func buildExternalVR(client *http.Client, vr *extractor.VideoResult, targetURL *url.URL) extractor.VideoResult {
	extVR := *vr
	extVR.Headers = common.ExportRequestHeaders(client, targetURL, vr.Referer, vr.Headers)
	// Referer is already merged into Headers (respecting overrides), avoid duplicate -e/--header flags.
	extVR.Referer = ""
	return extVR
}

func dispatchDirectDownload(ctx context.Context, client *http.Client, vr *extractor.VideoResult, targetURL *url.URL, opts common.DownloadOptions) (string, error) {
	ed := SelectDownloader("http", opts.Downloader)
	if ed == "" {
		ed = "native"
	}
	if !isValidDownloaderName(ed) {
		return "", fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
	}
	if ed == "native" {
		return downloadDirectVideo(ctx, client, vr, targetURL, opts)
	}

	argsMap := ParseDownloaderArgs(opts.DownloaderArgs...)
	inputArgs, extraArgs := externalArgsFor(argsMap, ed)

	rawExt := common.DetermineExt(targetURL.Path, "mp4")
	if common.IsManifestExtension(rawExt) {
		rawExt = "mp4"
	}
	targetExt := common.SanitizeExtension(rawExt, "mp4")
	outputFile := filepath.Join(opts.OutputDir, vr.Title+targetExt)

	extVR := buildExternalVR(client, vr, targetURL)

	switch ed {
	case "ffmpeg":
		if err := RunFFmpegDownloader(ctx, &extVR, targetURL.String(), outputFile, opts.ToStdout, inputArgs, extraArgs, opts.FFmpegLocation); err != nil {
			return "", err
		}
		if opts.ToStdout {
			return "-", nil
		}
		return outputFile, nil
	case "aria2c":
		if opts.ToStdout {
			return "", fmt.Errorf("aria2c does not support streaming to stdout; use --downloader native, ffmpeg, curl, or wget")
		}
		if err := RunAria2cDownloader(ctx, &extVR, targetURL.String(), outputFile, extraArgs, opts.RateLimit, false); err != nil {
			return "", err
		}
		return outputFile, nil
	case "curl":
		if err := RunCurlDownloader(ctx, &extVR, targetURL.String(), outputFile, opts.ToStdout, extraArgs, opts.RateLimit, opts.Quiet); err != nil {
			return "", err
		}
		if opts.ToStdout {
			return "-", nil
		}
		return outputFile, nil
	case "wget":
		if err := RunWgetDownloader(ctx, &extVR, targetURL.String(), outputFile, opts.ToStdout, extraArgs, opts.RateLimit, opts.Quiet); err != nil {
			return "", err
		}
		if opts.ToStdout {
			return "-", nil
		}
		return outputFile, nil
	default:
		return "", fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
	}
}

func DownloadVideo(ctx context.Context, client *http.Client, vr *extractor.VideoResult, opts common.DownloadOptions) (string, error) {
	if vr == nil {
		return "", fmt.Errorf("video result is nil")
	}

	outDir := opts.OutputDir
	quality := opts.Quality
	threads := opts.Threads
	vr.Title = common.SanitizeFilename(vr.Title)

	if opts.ToStdout || outDir == "-" {
		opts.ToStdout = true
	} else {
		if err := os.MkdirAll(outDir, 0755); err != nil {
			return "", fmt.Errorf("failed to create output directory %s: %w", outDir, err)
		}
	}

	workerCount := threads
	if workerCount < 1 {
		workerCount = 1
	} else if workerCount > common.MaxThreads {
		workerCount = common.MaxThreads
	}

	streamURL, err := common.ValidateRemoteURL(vr.StreamURL)
	if err != nil {
		return "", fmt.Errorf("invalid stream URL %q: %w", vr.StreamURL, err)
	}

	if isDirectVideoURL(streamURL) {
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}

	m3u8Bytes, finalM3u8URL, err := common.FetchBytesWithHeadersRetry(ctx, client, streamURL.String(), vr.Referer, vr.Headers, common.MaxPlaylistBytes, common.DefaultTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if common.IsManifestExtension(common.DetermineExt(streamURL.Path, "")) {
			return "", fmt.Errorf("failed to fetch HLS playlist %s: %w", streamURL.String(), err)
		}
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}
	if finalM3u8URL != nil {
		streamURL = finalM3u8URL
	}

	if isDirectVideoURL(streamURL) {
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}

	playlist, listType, err := DecodeHLSPlaylist(m3u8Bytes)
	if err != nil {
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}

	ed := SelectDownloader("m3u8", opts.Downloader)
	if ed == "" {
		ed = "native"
	}
	if !isValidDownloaderName(ed) {
		return "", fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
	}

	argsMap := ParseDownloaderArgs(opts.DownloaderArgs...)
	inputArgs, extraArgs := externalArgsFor(argsMap, ed)

	var masterPl *m3u8.MasterPlaylist
	var mediaPl *m3u8.MediaPlaylist
	var chunklistURL *url.URL
	var hasSeparateAudio bool
	selectedRes := "default"

	switch listType {
	case m3u8.MASTER:
		masterPl = playlist.(*m3u8.MasterPlaylist)
		bestVariant := SelectVariant(masterPl.Variants, quality)
		if bestVariant == nil {
			return "", fmt.Errorf("no valid stream variants found in master playlist")
		}
		if bestVariant.Resolution != "" {
			selectedRes = bestVariant.Resolution
		}

		for _, alt := range bestVariant.Alternatives {
			if alt != nil && strings.EqualFold(alt.Type, "AUDIO") && strings.TrimSpace(alt.URI) != "" {
				hasSeparateAudio = true
				if ed != "ffmpeg" {
					log.Printf("Warning: selected variant references a separate audio rendition (%s); output .ts may not include audio (use --downloader ffmpeg to mux audio)", alt.URI)
				}
				break
			}
		}

		chunklistURL, err = common.ResolveURL(streamURL, bestVariant.URI)
		if err != nil {
			return "", fmt.Errorf("failed to resolve chunklist URL: %w", err)
		}

	case m3u8.MEDIA:
		mediaPl = playlist.(*m3u8.MediaPlaylist)
		chunklistURL = streamURL

	default:
		return "", fmt.Errorf("unsupported playlist type: %v", listType)
	}

	// ffmpeg handles HLS natively, including encrypted/fMP4/separate-audio streams.
	if ed == "ffmpeg" {
		ffmpegInputURL := chunklistURL
		if masterPl != nil && hasSeparateAudio {
			ffmpegInputURL = streamURL
			fmt.Fprintf(os.Stderr, "Using master playlist for ffmpeg so separate audio rendition is muxed (selected target: %s)\n", selectedRes)
		}
		outputFile := filepath.Join(outDir, vr.Title+".mp4")
		extVR := buildExternalVR(client, vr, ffmpegInputURL)
		if err := RunFFmpegDownloader(ctx, &extVR, ffmpegInputURL.String(), outputFile, opts.ToStdout, inputArgs, extraArgs, opts.FFmpegLocation); err != nil {
			return "", err
		}
		if opts.ToStdout {
			return "-", nil
		}
		return outputFile, nil
	}

	// For native, curl, wget, and aria2c: resolve the media playlist and fetch each segment.
	if mediaPl == nil {
		chunkBytes, finalChunkURL, err := common.FetchBytesWithHeadersRetry(ctx, client, chunklistURL.String(), vr.Referer, vr.Headers, common.MaxPlaylistBytes, common.DefaultTimeout)
		if err != nil {
			return "", fmt.Errorf("failed to fetch chunklist: %w", err)
		}
		if finalChunkURL != nil {
			chunklistURL = finalChunkURL
		}

		mediaPl, err = DecodeMediaPlaylist(chunkBytes)
		if err != nil {
			return "", fmt.Errorf("failed to decode chunklist: %w", err)
		}
	}

	var validSegments []*m3u8.MediaSegment
	for _, s := range mediaPl.Segments {
		if s != nil && strings.TrimSpace(s.URI) != "" {
			validSegments = append(validSegments, s)
		}
	}
	if len(validSegments) == 0 {
		return "", fmt.Errorf("no media segments found in playlist")
	}

	if err := ValidateMediaPlaylistSupport(mediaPl, validSegments); err != nil {
		return "", fmt.Errorf("unsupported HLS stream format: %w", err)
	}

	limiter := common.NewRateLimiter(opts.RateLimit)
	useANSI := !opts.Quiet && common.AllowProgressANSI(os.Stderr)

	if opts.ToStdout {
		if ed == "aria2c" {
			return "", fmt.Errorf("aria2c does not support streaming to stdout; use --downloader native, ffmpeg, curl, or wget")
		}
		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "Streaming %d segments to stdout (Resolution: %s, Downloader: %s)...\n", len(validSegments), selectedRes, ed)
		}
		for i, seg := range validSegments {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			segURL, err := common.ResolveURL(chunklistURL, seg.URI)
			if err != nil {
				return "", fmt.Errorf("failed to resolve segment %d URL: %w", i, err)
			}
			switch ed {
			case "curl":
				extVR := buildExternalVR(client, vr, segURL)
				if err := RunCurlDownloader(ctx, &extVR, segURL.String(), "", true, extraArgs, opts.RateLimit, true); err != nil {
					return "", fmt.Errorf("failed piping segment %d with curl: %w", i, err)
				}
			case "wget":
				extVR := buildExternalVR(client, vr, segURL)
				if err := RunWgetDownloader(ctx, &extVR, segURL.String(), "", true, extraArgs, opts.RateLimit, true); err != nil {
					return "", fmt.Errorf("failed piping segment %d with wget: %w", i, err)
				}
			default:
				if err := streamSegmentToStdout(ctx, client, segURL, vr.Referer, vr.Headers, limiter); err != nil {
					return "", fmt.Errorf("failed piping segment %d to stdout: %w", i, err)
				}
			}
			if useANSI {
				fmt.Fprintf(os.Stderr, "\r\033[KStreaming: [%d/%d] segments piped to stdout", i+1, len(validSegments))
			}
		}
		if useANSI {
			fmt.Fprintln(os.Stderr)
		}
		if !opts.Quiet {
			fmt.Fprintln(os.Stderr, "Finished streaming to stdout.")
		}
		return "-", nil
	}

	var existingFiles []string
	baseTitle := vr.Title
	title := baseTitle
	outputFile := filepath.Join(outDir, title+".ts")
	for counter := 1; ; counter++ {
		info, err := os.Stat(outputFile)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("failed to inspect output path %s: %w", outputFile, err)
		}
		if !info.IsDir() && info.Size() > 0 {
			existingFiles = append(existingFiles, outputFile)
		}
		title = fmt.Sprintf("%s_%d", baseTitle, counter)
		outputFile = filepath.Join(outDir, title+".ts")
	}

	if len(existingFiles) > 0 {
		match, err := FindExistingMatch(ctx, client, existingFiles, chunklistURL, validSegments, vr.Referer, vr.Headers)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			log.Printf("Warning: could not verify existing files (%v); proceeding with new file %s", err, outputFile)
		} else if match != "" {
			fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", match)
			return match, nil
		}
	}

	stableStreamKey := strings.ToLower(chunklistURL.Host) + chunklistURL.Path
	streamSum := sha256.Sum256([]byte(stableStreamKey))
	streamID := hex.EncodeToString(streamSum[:4])
	partsDir := filepath.Join(outDir, fmt.Sprintf(".%s_%s_parts", baseTitle, streamID))
	if err := os.MkdirAll(partsDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create temporary parts directory: %w", err)
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading: %s\n", title)
		fmt.Fprintf(os.Stderr, "Downloading %d segments (Resolution: %s, Downloader: %s)...\n", len(validSegments), selectedRes, ed)
	}

	var completedChunks int32
	var totalDownloadedBytes uint64
	var activeWorkers int32

	jobs := make(chan int, len(validSegments))
	for i := range validSegments {
		partFile := filepath.Join(partsDir, fmt.Sprintf("%05d.ts", i))
		if size, err := ValidateTSSegmentFile(partFile); err == nil {
			atomic.AddInt32(&completedChunks, 1)
			atomic.AddUint64(&totalDownloadedBytes, uint64(size))
			continue
		} else if !os.IsNotExist(err) {
			_ = os.Remove(partFile)
		}
		jobs <- i
	}
	close(jobs)

	pendingCount := len(jobs)
	if pendingCount < workerCount {
		workerCount = pendingCount
	}

	var perWorkerRate int64
	if opts.RateLimit > 0 && workerCount > 0 {
		perWorkerRate = max(opts.RateLimit/int64(workerCount), 1024)
	}

	uiCtx, uiCancel := context.WithCancel(context.Background())
	var uiWg sync.WaitGroup
	if useANSI {
		uiWg.Add(1)
		go func(initialBytes uint64) {
			defer uiWg.Done()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()

			lastBytes := initialBytes
			lastTime := time.Now()

			for {
				select {
				case <-uiCtx.Done():
					return
				case t := <-ticker.C:
					currentBytes := atomic.LoadUint64(&totalDownloadedBytes)
					completed := atomic.LoadInt32(&completedChunks)
					workers := atomic.LoadInt32(&activeWorkers)

					duration := t.Sub(lastTime).Seconds()
					var speed float64
					if duration > 0 && currentBytes >= lastBytes {
						speed = float64(currentBytes-lastBytes) / duration
					}

					lastBytes = currentBytes
					lastTime = t

					percent := float64(completed) / float64(len(validSegments)) * 100

					fmt.Fprintf(os.Stderr, "\r\033[K[%s] %.1f%% (%d/%d parts) | %s | %s/s | Workers: %d",
						common.FormatProgressBar(percent, 20),
						percent, completed, len(validSegments),
						common.FormatBytes(currentBytes),
						common.FormatBytes(uint64(speed)),
						workers,
					)
				}
			}
		}(atomic.LoadUint64(&totalDownloadedBytes))
	}

	downloadCtx, downloadCancel := context.WithCancel(ctx)
	defer downloadCancel()

	var wg sync.WaitGroup
	errChan := make(chan error, workerCount+1)

	for w := 0; w < workerCount; w++ {
		wg.Go(func() {
			for i := range jobs {
				if downloadCtx.Err() != nil {
					return
				}

				seg := validSegments[i]
				segURL, err := common.ResolveURL(chunklistURL, seg.URI)
				if err != nil {
					select {
					case errChan <- fmt.Errorf("segment %d invalid URL: %w", i, err):
					default:
					}
					downloadCancel()
					return
				}

				partFile := filepath.Join(partsDir, fmt.Sprintf("%05d.ts", i))
				tmpPartFile := partFile + ".tmp"

				var lastErr error
				waitTime := 2 * time.Second

				atomic.AddInt32(&activeWorkers, 1)
			retryLoop:
				for attempt := 1; attempt <= common.MaxRetries; attempt++ {
					if downloadCtx.Err() != nil {
						lastErr = downloadCtx.Err()
						break
					}

					if attempt > 1 {
						atomic.AddInt32(&activeWorkers, -1)
						timer := time.NewTimer(waitTime)
						select {
						case <-timer.C:
							atomic.AddInt32(&activeWorkers, 1)
						case <-downloadCtx.Done():
							timer.Stop()
							atomic.AddInt32(&activeWorkers, 1)
							lastErr = downloadCtx.Err()
							break retryLoop
						}
						waitTime *= 2
					}

					if ed != "native" {
						extVR := buildExternalVR(client, vr, segURL)
						var dlErr error
						switch ed {
						case "curl":
							dlErr = RunCurlDownloader(downloadCtx, &extVR, segURL.String(), tmpPartFile, false, extraArgs, perWorkerRate, true)
						case "wget":
							dlErr = RunWgetDownloader(downloadCtx, &extVR, segURL.String(), tmpPartFile, false, extraArgs, perWorkerRate, true)
						case "aria2c":
							dlErr = RunAria2cDownloader(downloadCtx, &extVR, segURL.String(), tmpPartFile, extraArgs, perWorkerRate, true)
						}
						if dlErr != nil {
							_ = os.Remove(tmpPartFile)
							lastErr = dlErr
							continue
						}
						segSize, valErr := ValidateTSSegmentFile(tmpPartFile)
						if valErr != nil {
							_ = os.Remove(tmpPartFile)
							lastErr = valErr
							continue
						}
						if err := os.Rename(tmpPartFile, partFile); err != nil {
							_ = os.Remove(tmpPartFile)
							lastErr = err
							continue
						}
						atomic.AddUint64(&totalDownloadedBytes, uint64(segSize))
						lastErr = nil
						break
					}

					segCtx, segCancel := context.WithTimeout(downloadCtx, 90*time.Second)
					reqSeg, err := http.NewRequestWithContext(segCtx, http.MethodGet, segURL.String(), nil)
					if err != nil {
						segCancel()
						lastErr = err
						continue
					}
					reqSeg.Header.Set("User-Agent", common.UserAgent)
					if vr.Referer != "" && !strings.ContainsAny(vr.Referer, "\r\n") {
						reqSeg.Header.Set("Referer", vr.Referer)
						if origin := common.OriginFromURL(vr.Referer); origin != "" {
							reqSeg.Header.Set("Origin", origin)
						}
					}
					for k, v := range vr.Headers {
						if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
							continue
						}
						if v == "" {
							reqSeg.Header.Del(k)
						} else {
							reqSeg.Header.Set(k, v)
						}
					}
					reqSeg.Header.Set("Accept-Encoding", "identity")

					respSeg, err := client.Do(reqSeg)
					if err != nil {
						segCancel()
						lastErr = err
						continue
					}

					if respSeg.StatusCode != http.StatusOK {
						wait := common.RetryDelay(respSeg, waitTime)
						retry := common.ShouldRetryStatus(respSeg.StatusCode)
						statusErr := fmt.Errorf("unexpected HTTP status %d", respSeg.StatusCode)
						respSeg.Body.Close()
						segCancel()
						lastErr = statusErr
						if !retry {
							break
						}
						waitTime = wait
						continue
					}

					expectedLen := respSeg.ContentLength

					out, err := os.OpenFile(tmpPartFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
					if err != nil {
						respSeg.Body.Close()
						segCancel()
						lastErr = err
						continue
					}

					bodyReader := io.LimitReader(respSeg.Body, common.MaxSegmentBytes+1)
					if limiter != nil {
						bodyReader = common.NewRateLimitedReader(segCtx, bodyReader, limiter)
					}
					pr := &progressReader{
						Reader:  bodyReader,
						counter: &totalDownloadedBytes,
					}
					written, copyErr := io.Copy(out, pr)
					syncErr := out.Sync()
					closeErr := out.Close()
					respSeg.Body.Close()
					segCancel()

					var segErr error
					switch {
					case copyErr != nil:
						segErr = copyErr
					case syncErr != nil:
						segErr = syncErr
					case closeErr != nil:
						segErr = closeErr
					case written > common.MaxSegmentBytes:
						segErr = fmt.Errorf("segment exceeded maximum size of %d bytes", common.MaxSegmentBytes)
					case expectedLen > 0 && !respSeg.Uncompressed && written != expectedLen:
						segErr = fmt.Errorf("incomplete segment read (%d of %d bytes)", written, expectedLen)
					default:
						_, segErr = ValidateTSSegmentFile(tmpPartFile)
					}

					if segErr != nil {
						if written > 0 {
							atomic.AddUint64(&totalDownloadedBytes, ^uint64(written-1))
						}
						_ = os.Remove(tmpPartFile)
						lastErr = segErr
						continue
					}

					if err := os.Rename(tmpPartFile, partFile); err != nil {
						if written > 0 {
							atomic.AddUint64(&totalDownloadedBytes, ^uint64(written-1))
						}
						_ = os.Remove(tmpPartFile)
						lastErr = err
						continue
					}

					lastErr = nil
					break
				}
				atomic.AddInt32(&activeWorkers, -1)

				if lastErr != nil {
					if ctx.Err() == nil {
						select {
						case errChan <- fmt.Errorf("segment %d failed: %w", i, lastErr):
						default:
						}
					}
					downloadCancel()
					return
				}

				atomic.AddInt32(&completedChunks, 1)
			}
		})
	}

	wg.Wait()
	uiCancel()
	uiWg.Wait()
	close(errChan)

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if err, ok := <-errChan; ok && err != nil {
		return "", err
	}

	currentBytes := atomic.LoadUint64(&totalDownloadedBytes)
	if useANSI {
		fmt.Fprintf(os.Stderr, "\r\033[K[%s] 100.0%% (%d/%d parts) | %s | 0 B/s | Workers: 0\n",
			common.FormatProgressBar(100.0, 20),
			len(validSegments), len(validSegments),
			common.FormatBytes(currentBytes),
		)
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Stitching segments into %s...\n", outputFile)
	}

	tmpOutputFile := outputFile + ".tmp"
	finalOut, err := os.OpenFile(tmpOutputFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", fmt.Errorf("failed to create temporary output file: %w", err)
	}

	for i := range validSegments {
		if ctx.Err() != nil {
			_ = finalOut.Close()
			_ = os.Remove(tmpOutputFile)
			return "", ctx.Err()
		}

		partPath := filepath.Join(partsDir, fmt.Sprintf("%05d.ts", i))
		expectedSize, err := ValidateTSSegmentFile(partPath)
		if err != nil {
			_ = finalOut.Close()
			_ = os.Remove(tmpOutputFile)
			return "", fmt.Errorf("invalid segment part %s: %w", partPath, err)
		}

		in, err := os.Open(partPath)
		if err != nil {
			_ = finalOut.Close()
			_ = os.Remove(tmpOutputFile)
			return "", fmt.Errorf("failed to open part %s: %w", partPath, err)
		}

		copied, copyErr := io.Copy(finalOut, in)
		closeErr := in.Close()
		if copyErr != nil || closeErr != nil || copied != expectedSize {
			_ = finalOut.Close()
			_ = os.Remove(tmpOutputFile)
			if copyErr != nil {
				return "", fmt.Errorf("failed to write part %s: %w", partPath, copyErr)
			}
			if closeErr != nil {
				return "", fmt.Errorf("failed to close part %s: %w", partPath, closeErr)
			}
			return "", fmt.Errorf("short write for part %s (%d of %d bytes)", partPath, copied, expectedSize)
		}
	}

	if err := finalOut.Sync(); err != nil {
		_ = finalOut.Close()
		_ = os.Remove(tmpOutputFile)
		return "", fmt.Errorf("failed to flush output file to disk: %w", err)
	}

	if err := finalOut.Close(); err != nil {
		_ = os.Remove(tmpOutputFile)
		return "", fmt.Errorf("failed to close output file: %w", err)
	}

	if err := common.SafeReplaceFile(tmpOutputFile, outputFile); err != nil {
		_ = os.Remove(tmpOutputFile)
		return "", fmt.Errorf("failed to move completed file into place: %w", err)
	}

	if err := os.RemoveAll(partsDir); err != nil {
		log.Printf("Warning: failed to remove temporary parts directory %s: %v", partsDir, err)
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", title, outputFile)
	}
	return outputFile, nil
}

func streamSegmentToStdout(ctx context.Context, client *http.Client, segURL *url.URL, referer string, headers map[string]string, limiter *common.RateLimiter) error {
	waitTime := 2 * time.Second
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
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, segURL.String(), nil)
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
			statusErr := fmt.Errorf("HTTP %s", resp.Status)
			resp.Body.Close()
			cancel()
			if !retry {
				return statusErr
			}
			lastErr = statusErr
			waitTime = wait
			continue
		}

		reader := io.LimitReader(resp.Body, common.MaxSegmentBytes+1)
		if limiter != nil {
			reader = common.NewRateLimitedReader(reqCtx, reader, limiter)
		}
		written, copyErr := io.Copy(os.Stdout, reader)
		resp.Body.Close()
		cancel()
		if copyErr != nil {
			return copyErr
		}
		if written > common.MaxSegmentBytes {
			return fmt.Errorf("segment exceeded maximum size of %d bytes", common.MaxSegmentBytes)
		}
		return nil
	}
	return lastErr
}

func isDirectVideoURL(u *url.URL) bool {
	return common.IsDirectMediaURL(u)
}

func downloadDirectVideo(ctx context.Context, client *http.Client, vr *extractor.VideoResult, targetURL *url.URL, opts common.DownloadOptions) (string, error) {
	limiter := common.NewRateLimiter(opts.RateLimit)
	useANSI := !opts.Quiet && common.AllowProgressANSI(os.Stderr)

	if opts.ToStdout {
		req, err := http.NewRequestWithContext(ctx, "GET", targetURL.String(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", common.UserAgent)
		if vr != nil && vr.Referer != "" && !strings.ContainsAny(vr.Referer, "\r\n") {
			req.Header.Set("Referer", vr.Referer)
			if origin := common.OriginFromURL(vr.Referer); origin != "" {
				req.Header.Set("Origin", origin)
			}
		}
		if vr != nil {
			for k, v := range vr.Headers {
				if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
					continue
				}
				req.Header.Set(k, v)
			}
		}

		resp, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("failed to stream direct video: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return "", fmt.Errorf("unexpected status %d while streaming to stdout", resp.StatusCode)
		}

		reader := common.NewRateLimitedReader(ctx, resp.Body, limiter)
		_, err = io.Copy(os.Stdout, reader)
		if err != nil {
			return "", fmt.Errorf("failed piping direct video to stdout: %w", err)
		}
		return "-", nil
	}

	outDir := opts.OutputDir
	rawExt := common.DetermineExt(targetURL.Path, "")
	urlHasDirectExt := common.IsDirectMediaExtension(rawExt)
	if !urlHasDirectExt {
		rawExt = "mp4"
	}
	ext := common.SanitizeExtension(rawExt, "mp4")
	title := common.SanitizeFilename(vr.Title)
	outputFile := filepath.Join(outDir, title+ext)
	partFile := outputFile + ".part"

	var totalSize int64 = -1
	if stat, err := os.Stat(outputFile); err == nil && stat.Size() > 0 {
		if probe, probeErr := common.ProbeRemoteFile(ctx, client, targetURL, vr.Referer, vr.Headers); probeErr == nil && probe.TotalSize > 0 {
			totalSize = probe.TotalSize
		}
		if totalSize > 0 && stat.Size() == totalSize {
			if !opts.Quiet {
				fmt.Fprintf(os.Stderr, "File already downloaded: %s\n", outputFile)
			}
			return outputFile, nil
		}
		if totalSize <= 0 {
			if !opts.Quiet {
				fmt.Fprintf(os.Stderr, "File already exists: %s\n", outputFile)
			}
			return outputFile, nil
		}
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading: %s\n", title)
	}

	var startOffset int64 = 0
	if stat, err := os.Stat(partFile); err == nil && stat.Size() > 0 {
		startOffset = stat.Size()
	}

	getReq, err := http.NewRequestWithContext(ctx, "GET", targetURL.String(), nil)
	if err != nil {
		return "", err
	}
	getReq.Header.Set("User-Agent", common.UserAgent)
	if vr.Referer != "" && !strings.ContainsAny(vr.Referer, "\r\n") {
		getReq.Header.Set("Referer", vr.Referer)
		if origin := common.OriginFromURL(vr.Referer); origin != "" {
			getReq.Header.Set("Origin", origin)
		}
	}
	for k, v := range vr.Headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			continue
		}
		getReq.Header.Set(k, v)
	}

	if startOffset > 0 {
		getReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", startOffset))
	}

	getResp, err := client.Do(getReq)
	if err != nil {
		return "", fmt.Errorf("failed to start download: %w", err)
	}
	defer func() {
		if getResp != nil && getResp.Body != nil {
			_ = getResp.Body.Close()
		}
	}()

	if getResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if totalSize > 0 && startOffset >= totalSize {
			if err := os.Rename(partFile, outputFile); err == nil {
				fmt.Fprintf(os.Stderr, "File already downloaded: %s\n", outputFile)
				return outputFile, nil
			}
		}
		_ = getResp.Body.Close()
		getResp = nil
		startOffset = 0
		getReq.Header.Del("Range")
		retryResp, err := client.Do(getReq)
		if err != nil {
			return "", fmt.Errorf("failed to restart download from beginning: %w", err)
		}
		getResp = retryResp
	}

	if getResp.StatusCode != http.StatusOK && getResp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("unexpected status %d while downloading %s", getResp.StatusCode, targetURL.String())
	}

	if !urlHasDirectExt && startOffset == 0 {
		if hdrExt := common.DetectExtFromHeaders(getResp.Header, ""); common.IsDirectMediaExtension(hdrExt) {
			ext = common.SanitizeExtension(hdrExt, "mp4")
			outputFile = filepath.Join(outDir, title+ext)
			partFile = outputFile + ".part"
		}
	}

	var out *os.File
	if getResp.StatusCode == http.StatusPartialContent {
		out, err = os.OpenFile(partFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	} else {
		startOffset = 0
		out, err = os.OpenFile(partFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	}
	if err != nil {
		return "", fmt.Errorf("failed to open part file: %w", err)
	}

	if totalSize <= 0 && getResp.ContentLength > 0 {
		totalSize = startOffset + getResp.ContentLength
	}

	var downloaded uint64 = uint64(startOffset)
	bodyReader := common.NewRateLimitedReader(ctx, getResp.Body, limiter)
	pr := &progressReader{
		Reader:  bodyReader,
		counter: &downloaded,
	}

	uiCtx, uiCancel := context.WithCancel(ctx)
	defer uiCancel()
	var uiWg sync.WaitGroup
	if useANSI {
		uiWg.Go(func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			lastBytes := downloaded
			lastTime := time.Now()

			for {
				select {
				case <-uiCtx.Done():
					return
				case now := <-ticker.C:
					currBytes := atomic.LoadUint64(&downloaded)
					deltaBytes := currBytes - lastBytes
					deltaTime := now.Sub(lastTime).Seconds()
					var speed float64
					if deltaTime > 0 {
						speed = float64(deltaBytes) / deltaTime
					}
					lastBytes = currBytes
					lastTime = now

					if totalSize > 0 {
						percent := (float64(currBytes) / float64(totalSize)) * 100.0
						fmt.Fprintf(os.Stderr, "\r\033[K[%s] %.1f%% | %s / %s | %s/s",
							common.FormatProgressBar(percent, 20),
							percent,
							common.FormatBytes(currBytes),
							common.FormatBytes(uint64(totalSize)),
							common.FormatBytes(uint64(speed)),
						)
					} else {
						fmt.Fprintf(os.Stderr, "\r\033[K%s | %s/s",
							common.FormatBytes(currBytes),
							common.FormatBytes(uint64(speed)),
						)
					}
				}
			}
		})
	}

	written, copyErr := io.Copy(out, pr)
	syncErr := out.Sync()
	closeErr := out.Close()
	uiCancel()
	uiWg.Wait()

	if copyErr != nil {
		return "", fmt.Errorf("download interrupted: %w", copyErr)
	}
	if syncErr != nil {
		return "", fmt.Errorf("failed to sync part file: %w", syncErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("failed to close part file: %w", closeErr)
	}
	if getResp.ContentLength > 0 && !getResp.Uncompressed && written != getResp.ContentLength {
		return "", fmt.Errorf("incomplete download (%d of %d bytes)", written, getResp.ContentLength)
	}

	if err := common.SafeReplaceFile(partFile, outputFile); err != nil {
		return "", fmt.Errorf("failed to finalize file: %w", err)
	}

	finalBytes := atomic.LoadUint64(&downloaded)
	if useANSI {
		fmt.Fprintf(os.Stderr, "\r\033[K[%s] 100.0%% | %s | 0 B/s\n",
			common.FormatProgressBar(100.0, 20),
			common.FormatBytes(finalBytes),
		)
	}
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", title, outputFile)
	}
	return outputFile, nil
}
