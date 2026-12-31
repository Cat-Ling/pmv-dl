package downloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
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

var errRangeUnsupported = errors.New("server ignored Range request")

func applyMediaHeaders(req *http.Request, referer string, headers map[string]string) {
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
	extVR.Referer = ""
	return extVR
}

func nextAvailableOutputPath(outDir, baseTitle, ext string) string {
	title := baseTitle
	outputFile := filepath.Join(outDir, title+ext)
	for counter := 1; ; counter++ {
		if _, err := os.Stat(outputFile); os.IsNotExist(err) {
			return outputFile
		}
		title = fmt.Sprintf("%s_%d", baseTitle, counter)
		outputFile = filepath.Join(outDir, title+ext)
	}
}

func muxVideoAndAudio(ctx context.Context, ffmpegBin, videoPath, audioPath, outputFile string) error {
	ext := filepath.Ext(outputFile)
	base := strings.TrimSuffix(outputFile, ext)
	tmpOut := base + ".mux.tmp" + ext

	vExt := strings.ToLower(filepath.Ext(videoPath))
	aExt := strings.ToLower(filepath.Ext(audioPath))
	outExt := strings.ToLower(ext)
	tryBSF := (outExt == ".mp4" || outExt == ".mov") && (aExt == ".ts" || aExt == ".aac" || vExt == ".ts")

	runMux := func(withBSF bool) error {
		args := []string{
			"-y", "-hide_banner",
			"-i", videoPath,
			"-i", audioPath,
			"-map", "0:v:0?",
			"-map", "1:a:0?",
			"-c", "copy",
		}
		if withBSF {
			args = append(args, "-bsf:a", "aac_adtstoasc")
		}
		if outExt == ".mp4" || outExt == ".mov" {
			args = append(args, "-movflags", "+faststart")
		}
		args = append(args, tmpOut)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}

	err := runMux(tryBSF)
	if err != nil && tryBSF {
		_ = os.Remove(tmpOut)
		err = runMux(false)
	}
	if err != nil {
		_ = os.Remove(tmpOut)
		return fmt.Errorf("failed to mux video and audio: %w", err)
	}
	if err := common.SafeReplaceFile(tmpOut, outputFile); err != nil {
		_ = os.Remove(tmpOut)
		return fmt.Errorf("failed to finalize muxed output: %w", err)
	}
	return nil
}

func dispatchDirectDownload(ctx context.Context, client *http.Client, vr *extractor.VideoResult, targetURL *url.URL, opts common.DownloadOptions) (string, bool, error) {
	ed := SelectDownloader("http", opts.Downloader)
	if ed == "" {
		ed = "native"
	}
	if !isValidDownloaderName(ed) {
		return "", false, fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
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
	if !opts.ToStdout && !opts.ForceOverwrites {
		if existing := existingOutputFile(opts.OutputDir, vr.Title, targetExt, opts); existing != "" {
			if !opts.Quiet {
				fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
			}
			return existing, true, nil
		}
	}
	outputFile := filepath.Join(opts.OutputDir, vr.Title+targetExt)

	extVR := buildExternalVR(client, vr, targetURL)

	switch ed {
	case "ffmpeg":
		if err := RunFFmpegDownloader(ctx, &extVR, targetURL.String(), outputFile, opts.ToStdout, inputArgs, extraArgs, opts.FFmpegLocation); err != nil {
			return "", false, err
		}
		if opts.ToStdout {
			return "-", false, nil
		}
		return outputFile, false, nil
	case "aria2c":
		if opts.ToStdout {
			return "", false, fmt.Errorf("aria2c does not support streaming to stdout; use -downloader native, ffmpeg, curl, or wget")
		}
		if err := RunAria2cDownloader(ctx, &extVR, targetURL.String(), outputFile, extraArgs, opts.RateLimit, false); err != nil {
			return "", false, err
		}
		return outputFile, false, nil
	case "curl":
		if err := RunCurlDownloader(ctx, &extVR, targetURL.String(), outputFile, opts.ToStdout, extraArgs, opts.RateLimit, opts.Quiet); err != nil {
			return "", false, err
		}
		if opts.ToStdout {
			return "-", false, nil
		}
		return outputFile, false, nil
	case "wget":
		if err := RunWgetDownloader(ctx, &extVR, targetURL.String(), outputFile, opts.ToStdout, extraArgs, opts.RateLimit, opts.Quiet); err != nil {
			return "", false, err
		}
		if opts.ToStdout {
			return "-", false, nil
		}
		return outputFile, false, nil
	default:
		return "", false, fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
	}
}

func DownloadVideo(ctx context.Context, client *http.Client, vr *extractor.VideoResult, opts common.DownloadOptions) (string, error) {
	out, _, err := downloadVideo(ctx, client, vr, opts)
	return out, err
}

func downloadVideo(ctx context.Context, client *http.Client, vr *extractor.VideoResult, opts common.DownloadOptions) (string, bool, error) {
	if vr == nil {
		return "", false, fmt.Errorf("video result is nil")
	}

	outDir := opts.OutputDir
	quality := opts.Quality
	threads := opts.Threads
	vr.Title = common.SanitizeFilename(vr.Title)

	if opts.ToStdout || outDir == "-" {
		opts.ToStdout = true
	} else {
		if err := os.MkdirAll(outDir, 0755); err != nil {
			return "", false, fmt.Errorf("failed to create output directory %s: %w", outDir, err)
		}
	}

	workerCount := min(max(threads, 1), common.MaxThreads)
	opts.Threads = workerCount

	streamURL, err := common.ValidateRemoteURL(vr.StreamURL)
	if err != nil {
		return "", false, fmt.Errorf("invalid stream URL %q: %w", vr.StreamURL, err)
	}

	if isDirectVideoURL(streamURL) {
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}

	manifestBytes, finalURL, err := common.FetchBytesWithHeadersRetry(ctx, client, streamURL.String(), vr.Referer, vr.Headers, common.MaxPlaylistBytes, common.DefaultTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if common.IsManifestExtension(common.DetermineExt(streamURL.Path, "")) {
			return "", false, fmt.Errorf("failed to fetch manifest %s: %w", streamURL.String(), err)
		}
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}
	if finalURL != nil {
		streamURL = finalURL
	}

	if isDirectVideoURL(streamURL) {
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}

	if IsDASHManifest(streamURL, manifestBytes) {
		return downloadDASH(ctx, client, vr, streamURL, manifestBytes, opts)
	}

	playlist, listType, err := DecodeHLSPlaylist(manifestBytes)
	if err != nil {
		return dispatchDirectDownload(ctx, client, vr, streamURL, opts)
	}

	ed := SelectDownloader("m3u8", opts.Downloader)
	if ed == "" {
		ed = "native"
	}
	if !isValidDownloaderName(ed) {
		return "", false, fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
	}

	argsMap := ParseDownloaderArgs(opts.DownloaderArgs...)
	inputArgs, extraArgs := externalArgsFor(argsMap, ed)

	var masterPl *m3u8.MasterPlaylist
	var mediaPl *m3u8.MediaPlaylist
	var chunkBytes []byte
	var chunklistURL *url.URL
	var audioAlt *m3u8.Alternative
	selectedRes := "default"

	switch listType {
	case m3u8.MASTER:
		masterPl = playlist.(*m3u8.MasterPlaylist)
		bestVariant := SelectVariant(masterPl.Variants, quality)
		if bestVariant == nil {
			return "", false, fmt.Errorf("no valid stream variants found in master playlist")
		}
		if bestVariant.Resolution != "" {
			selectedRes = bestVariant.Resolution
		}
		audioAlt = SelectAudioAlternative(bestVariant)

		chunklistURL, err = common.ResolveURL(streamURL, bestVariant.URI)
		if err != nil {
			return "", false, fmt.Errorf("failed to resolve chunklist URL: %w", err)
		}

	case m3u8.MEDIA:
		mediaPl = playlist.(*m3u8.MediaPlaylist)
		chunkBytes = manifestBytes
		chunklistURL = streamURL

	default:
		return "", false, fmt.Errorf("unsupported playlist type: %v", listType)
	}

	// ffmpeg handles HLS natively, including separate audio renditions and DRM-adjacent formats.
	if ed == "ffmpeg" {
		if !opts.ToStdout && !opts.ForceOverwrites {
			if existing := existingOutputFile(outDir, vr.Title, ".mp4", opts); existing != "" {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
				}
				return existing, true, nil
			}
		}
		ffmpegInputURL := chunklistURL
		if masterPl != nil && audioAlt != nil {
			ffmpegInputURL = streamURL
			if !opts.Quiet {
				fmt.Fprintf(os.Stderr, "Using master playlist for ffmpeg so separate audio rendition is muxed (selected target: %s)\n", selectedRes)
			}
		}
		outputFile := filepath.Join(outDir, vr.Title+".mp4")
		extVR := buildExternalVR(client, vr, ffmpegInputURL)
		if err := RunFFmpegDownloader(ctx, &extVR, ffmpegInputURL.String(), outputFile, opts.ToStdout, inputArgs, extraArgs, opts.FFmpegLocation); err != nil {
			return "", false, err
		}
		if opts.ToStdout {
			return "-", false, nil
		}
		return outputFile, false, nil
	}

	if mediaPl == nil {
		var finalChunkURL *url.URL
		chunkBytes, finalChunkURL, err = common.FetchBytesWithHeadersRetry(ctx, client, chunklistURL.String(), vr.Referer, vr.Headers, common.MaxPlaylistBytes, common.DefaultTimeout)
		if err != nil {
			return "", false, fmt.Errorf("failed to fetch chunklist: %w", err)
		}
		if finalChunkURL != nil {
			chunklistURL = finalChunkURL
		}
		mediaPl, err = DecodeMediaPlaylist(chunkBytes)
		if err != nil {
			return "", false, fmt.Errorf("failed to decode chunklist: %w", err)
		}
	}

	segments, isFMP4, err := ResolveHLSSegments(chunkBytes, mediaPl)
	if err != nil {
		return "", false, fmt.Errorf("unsupported HLS stream format: %w", err)
	}

	// Separate audio rendition: download both tracks and mux with ffmpeg.
	if audioAlt != nil && !opts.ToStdout {
		if !opts.ForceOverwrites {
			if existing := existingOutputFile(outDir, vr.Title, ".mp4", opts); existing != "" {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
				}
				return existing, true, nil
			}
		}
		ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
		if err != nil {
			return "", false, err
		}
		audioPlURL, err := common.ResolveURL(streamURL, audioAlt.URI)
		if err != nil {
			return "", false, fmt.Errorf("failed to resolve audio rendition URL: %w", err)
		}
		audioBytes, finalAudioURL, err := common.FetchBytesWithHeadersRetry(ctx, client, audioPlURL.String(), vr.Referer, vr.Headers, common.MaxPlaylistBytes, common.DefaultTimeout)
		if err != nil {
			return "", false, fmt.Errorf("failed to fetch audio rendition playlist: %w", err)
		}
		if finalAudioURL != nil {
			audioPlURL = finalAudioURL
		}
		audioPl, err := DecodeMediaPlaylist(audioBytes)
		if err != nil {
			return "", false, fmt.Errorf("failed to decode audio rendition playlist: %w", err)
		}
		audioSegs, audioIsFMP4, err := ResolveHLSSegments(audioBytes, audioPl)
		if err != nil {
			return "", false, fmt.Errorf("unsupported HLS audio rendition: %w", err)
		}

		vExt := ".ts"
		if isFMP4 {
			vExt = ".mp4"
		}
		aExt := ".ts"
		if audioIsFMP4 {
			aExt = ".m4a"
		}
		outputFile := filepath.Join(outDir, vr.Title+".mp4")
		if !opts.ForceOverwrites {
			outputFile = nextAvailableOutputPath(outDir, vr.Title, ".mp4")
		}
		vidTmp := filepath.Join(outDir, fmt.Sprintf(".%s.hls_video.tmp%s", vr.Title, vExt))
		audTmp := filepath.Join(outDir, fmt.Sprintf(".%s.hls_audio.tmp%s", vr.Title, aExt))
		defer os.Remove(vidTmp)
		defer os.Remove(audTmp)

		if _, err := downloadHLSTrack(ctx, client, vr, chunklistURL, segments, isFMP4, false, vidTmp, ed, extraArgs, selectedRes, opts); err != nil {
			return "", false, fmt.Errorf("HLS video track failed: %w", err)
		}
		if _, err := downloadHLSTrack(ctx, client, vr, audioPlURL, audioSegs, audioIsFMP4, true, audTmp, ed, extraArgs, "audio", opts); err != nil {
			return "", false, fmt.Errorf("HLS audio track failed: %w", err)
		}
		if err := muxVideoAndAudio(ctx, ffmpegBin, vidTmp, audTmp, outputFile); err != nil {
			return "", false, err
		}
		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", filepath.Base(outputFile), outputFile)
		}
		return outputFile, false, nil
	}

	targetExt := ".ts"
	if isFMP4 {
		targetExt = ".mp4"
	}

	if opts.ToStdout {
		out, err := downloadHLSTrack(ctx, client, vr, chunklistURL, segments, isFMP4, false, "", ed, extraArgs, selectedRes, opts)
		return out, false, err
	}

	baseTitle := vr.Title
	outputFile := filepath.Join(outDir, baseTitle+targetExt)

	if !opts.ForceOverwrites {
		finalExt := resolvedFinalExt(targetExt, opts)
		if finalExt != ".ts" {
			if existing := existingOutputFile(outDir, baseTitle, targetExt, opts); existing != "" {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
				}
				return existing, true, nil
			}
			if !isFMP4 {
				// Auto-remuxed or post-processed TS: download to base .ts name cleanly.
				outputFile = filepath.Join(outDir, baseTitle+targetExt)
			} else {
				outputFile = nextAvailableOutputPath(outDir, baseTitle, targetExt)
			}
		} else {
			// Raw .ts output: scan existing files and byte-probe unencrypted non-byte-range streams.
			var existingFiles []string
			title := baseTitle
			for counter := 1; ; counter++ {
				info, err := os.Stat(outputFile)
				if os.IsNotExist(err) {
					break
				}
				if err != nil {
					return "", false, fmt.Errorf("failed to inspect output path %s: %w", outputFile, err)
				}
				if !info.IsDir() && info.Size() > 0 {
					existingFiles = append(existingFiles, outputFile)
				}
				title = fmt.Sprintf("%s_%d", baseTitle, counter)
				outputFile = filepath.Join(outDir, title+targetExt)
			}

			if len(existingFiles) > 0 {
				if segments[0].KeyMethod == "NONE" && segments[0].ByteRange == nil {
					var validSegments []*m3u8.MediaSegment
					for _, s := range mediaPl.Segments {
						if s != nil && strings.TrimSpace(s.URI) != "" {
							validSegments = append(validSegments, s)
						}
					}
					match, err := FindExistingMatch(ctx, client, existingFiles, chunklistURL, validSegments, vr.Referer, vr.Headers)
					if ctx.Err() != nil {
						return "", false, ctx.Err()
					}
					if err != nil {
						log.Printf("Warning: could not verify existing files (%v); proceeding with new file %s", err, outputFile)
					} else if match != "" {
						if !opts.Quiet {
							fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", match)
						}
						return match, true, nil
					}
				} else {
					if !opts.Quiet {
						fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existingFiles[0])
					}
					return existingFiles[0], true, nil
				}
			}
		}
	}

	out, err := downloadHLSTrack(ctx, client, vr, chunklistURL, segments, isFMP4, false, outputFile, ed, extraArgs, selectedRes, opts)
	return out, false, err
}

func fetchHLSKey(ctx context.Context, client *http.Client, baseURL *url.URL, keyURI string, referer string, headers map[string]string) ([]byte, error) {
	if len(keyURI) >= 5 && strings.EqualFold(keyURI[:5], "data:") {
		key, err := DecodeDataURI(keyURI)
		if err != nil {
			return nil, fmt.Errorf("failed decoding inline AES-128 key: %w", err)
		}
		if len(key) != 16 {
			return nil, fmt.Errorf("invalid inline AES-128 key length %d", len(key))
		}
		return key, nil
	}
	u, err := common.ResolveURL(baseURL, keyURI)
	if err != nil {
		return nil, fmt.Errorf("invalid AES-128 key URL %q: %w", keyURI, err)
	}
	key, err := fetchBytesWithRangeRetry(ctx, client, u, referer, headers, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed fetching AES-128 key %s: %w", u.String(), err)
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("invalid AES-128 key length %d from %s", len(key), u.String())
	}
	return key, nil
}

func mapCacheKey(m *HLSMapSection) string {
	if m == nil {
		return ""
	}
	if m.ByteRange == nil {
		return m.URI
	}
	return fmt.Sprintf("%s#%d:%d", m.URI, m.ByteRange.Offset, m.ByteRange.Limit)
}

func downloadHLSTrack(
	ctx context.Context,
	client *http.Client,
	vr *extractor.VideoResult,
	chunklistURL *url.URL,
	segments []ResolvedHLSSegment,
	isFMP4 bool,
	allowAudioRaw bool,
	outputFile string,
	ed string,
	extraArgs []string,
	selectedRes string,
	opts common.DownloadOptions,
) (string, error) {
	limiter := common.NewRateLimiter(opts.RateLimit)
	useANSI := !opts.Quiet && common.AllowProgressANSI(os.Stderr)

	// Pre-fetch and cache unique AES-128 keys.
	keyCache := make(map[string][]byte)
	for _, seg := range segments {
		if seg.KeyMethod == "AES-128" && seg.KeyURI != "" {
			if _, ok := keyCache[seg.KeyURI]; !ok {
				k, err := fetchHLSKey(ctx, client, chunklistURL, seg.KeyURI, vr.Referer, vr.Headers)
				if err != nil {
					return "", err
				}
				keyCache[seg.KeyURI] = k
			}
		}
	}

	// Pre-fetch and cache unique #EXT-X-MAP init sections.
	mapCache := make(map[string][]byte)
	for _, seg := range segments {
		if seg.Map == nil {
			continue
		}
		mk := mapCacheKey(seg.Map)
		if _, ok := mapCache[mk]; ok {
			continue
		}
		mapURL, err := common.ResolveURL(chunklistURL, seg.Map.URI)
		if err != nil {
			return "", fmt.Errorf("failed resolving #EXT-X-MAP URI %q: %w", seg.Map.URI, err)
		}
		initData, err := fetchBytesWithRangeRetry(ctx, client, mapURL, vr.Referer, vr.Headers, seg.Map.ByteRange, limiter)
		if err != nil {
			return "", fmt.Errorf("failed fetching #EXT-X-MAP %s: %w", mapURL.String(), err)
		}
		if seg.KeyMethod == "AES-128" && !bytes.Contains(initData[:min(len(initData), 16)], []byte("ftyp")) {
			if dec, decErr := DecryptAES128CBC(initData, keyCache[seg.KeyURI], seg.KeyIV); decErr == nil {
				initData = dec
			}
		}
		mapCache[mk] = initData
	}

	validatePart := func(path string) (int64, error) {
		if isFMP4 {
			return ValidateFMP4SegmentFile(path)
		}
		if allowAudioRaw {
			stat, err := os.Stat(path)
			if err != nil {
				return 0, err
			}
			if stat.IsDir() || stat.Size() == 0 {
				return 0, errors.New("empty audio segment")
			}
			return stat.Size(), nil
		}
		return ValidateTSSegmentFile(path)
	}

	if opts.ToStdout {
		if ed == "aria2c" {
			return "", fmt.Errorf("aria2c does not support streaming to stdout; use -downloader native, ffmpeg, curl, or wget")
		}
		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "Streaming %d segments to stdout (Resolution: %s, Downloader: %s)...\n", len(segments), selectedRes, ed)
		}
		var lastMapKey string
		for i, seg := range segments {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if seg.Map != nil {
				mk := mapCacheKey(seg.Map)
				if mk != lastMapKey {
					if _, err := os.Stdout.Write(mapCache[mk]); err != nil {
						return "", err
					}
					lastMapKey = mk
				}
			}
			segURL, err := common.ResolveURL(chunklistURL, seg.URI)
			if err != nil {
				return "", fmt.Errorf("failed to resolve segment %d URL: %w", i, err)
			}
			if seg.KeyMethod == "NONE" && seg.ByteRange == nil && (ed == "curl" || ed == "wget") {
				extVR := buildExternalVR(client, vr, segURL)
				if ed == "curl" {
					if err := RunCurlDownloader(ctx, &extVR, segURL.String(), "", true, extraArgs, opts.RateLimit, true); err != nil {
						return "", fmt.Errorf("failed piping segment %d with curl: %w", i, err)
					}
				} else {
					if err := RunWgetDownloader(ctx, &extVR, segURL.String(), "", true, extraArgs, opts.RateLimit, true); err != nil {
						return "", fmt.Errorf("failed piping segment %d with wget: %w", i, err)
					}
				}
			} else {
				data, err := fetchBytesWithRangeRetry(ctx, client, segURL, vr.Referer, vr.Headers, seg.ByteRange, limiter)
				if err != nil {
					return "", fmt.Errorf("failed to fetch segment %d: %w", i, err)
				}
				if seg.KeyMethod == "AES-128" {
					data, err = DecryptAES128CBC(data, keyCache[seg.KeyURI], seg.KeyIV)
					if err != nil {
						return "", fmt.Errorf("failed to decrypt segment %d: %w", i, err)
					}
				}
				if _, err := os.Stdout.Write(data); err != nil {
					return "", fmt.Errorf("failed piping segment %d to stdout: %w", i, err)
				}
			}
			if useANSI {
				fmt.Fprintf(os.Stderr, "\r\033[KStreaming: [%d/%d] segments piped to stdout", i+1, len(segments))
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

	outDir := filepath.Dir(outputFile)
	baseName := strings.TrimSuffix(filepath.Base(outputFile), filepath.Ext(outputFile))
	stableStreamKey := strings.ToLower(chunklistURL.Host) + chunklistURL.Path
	streamSum := sha256.Sum256([]byte(stableStreamKey))
	streamID := hex.EncodeToString(streamSum[:4])
	partsDir := filepath.Join(outDir, fmt.Sprintf(".%s_%s_parts", baseName, streamID))
	if err := os.MkdirAll(partsDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create temporary parts directory: %w", err)
	}

	partExt := ".ts"
	if isFMP4 {
		partExt = ".m4s"
	}

	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading: %s\n", baseName)
		fmt.Fprintf(os.Stderr, "Downloading %d segments (Resolution: %s, Downloader: %s)...\n", len(segments), selectedRes, ed)
	}

	prog := newSegmentProgress(len(segments))

	jobs := make(chan int, len(segments))
	for i := range segments {
		partFile := filepath.Join(partsDir, fmt.Sprintf("%05d%s", i, partExt))
		if size, err := validatePart(partFile); err == nil {
			prog.AddPreCompleted(size)
			continue
		} else if !os.IsNotExist(err) {
			_ = os.Remove(partFile)
		}
		jobs <- i
	}
	close(jobs)

	workerCount := min(max(opts.Threads, 1), common.MaxThreads)
	if pendingCount := len(jobs); pendingCount < workerCount {
		workerCount = pendingCount
	}
	var perWorkerRate int64
	if opts.RateLimit > 0 && workerCount > 0 {
		perWorkerRate = max(opts.RateLimit/int64(workerCount), 1024)
	}

	stopUI := prog.StartUI(useANSI)

	downloadCtx, downloadCancel := context.WithCancel(ctx)
	defer downloadCancel()

	var wg sync.WaitGroup
	errChan := make(chan error, max(workerCount, 1)+1)

	for range workerCount {
		wg.Go(func() {
			for i := range jobs {
				if downloadCtx.Err() != nil {
					return
				}

				seg := segments[i]
				segURL, err := common.ResolveURL(chunklistURL, seg.URI)
				if err != nil {
					select {
					case errChan <- fmt.Errorf("segment %d invalid URL: %w", i, err):
					default:
					}
					downloadCancel()
					return
				}

				partFile := filepath.Join(partsDir, fmt.Sprintf("%05d%s", i, partExt))
				tmpPartFile := partFile + ".tmp"

				var lastErr error
				waitTime := 2 * time.Second
				useExternal := ed != "native" && !(seg.ByteRange != nil && (ed == "wget" || ed == "aria2c"))

				prog.activeWorkers.Add(1)
			retryLoop:
				for attempt := 1; attempt <= common.MaxRetries; attempt++ {
					if downloadCtx.Err() != nil {
						lastErr = downloadCtx.Err()
						break
					}
					if attempt > 1 {
						prog.activeWorkers.Add(-1)
						timer := time.NewTimer(waitTime)
						select {
						case <-timer.C:
							prog.activeWorkers.Add(1)
						case <-downloadCtx.Done():
							timer.Stop()
							prog.activeWorkers.Add(1)
							lastErr = downloadCtx.Err()
							break retryLoop
						}
						waitTime *= 2
					}

					if useExternal {
						extVR := buildExternalVR(client, vr, segURL)
						extArgs := extraArgs
						var dlErr error
						prog.BeginExternal(tmpPartFile)
						switch ed {
						case "curl":
							if seg.ByteRange != nil {
								extArgs = append(append([]string(nil), extraArgs...), "-r", fmt.Sprintf("%d-%d", seg.ByteRange.Offset, seg.ByteRange.Offset+seg.ByteRange.Limit-1))
							}
							dlErr = RunCurlDownloader(downloadCtx, &extVR, segURL.String(), tmpPartFile, false, extArgs, perWorkerRate, true)
						case "wget":
							dlErr = RunWgetDownloader(downloadCtx, &extVR, segURL.String(), tmpPartFile, false, extArgs, perWorkerRate, true)
						case "aria2c":
							dlErr = RunAria2cDownloader(downloadCtx, &extVR, segURL.String(), tmpPartFile, extArgs, perWorkerRate, true)
						}
						if dlErr != nil {
							prog.AbortExternal(tmpPartFile)
							_ = os.Remove(tmpPartFile)
							lastErr = dlErr
							continue
						}
						if seg.KeyMethod == "AES-128" {
							encData, readErr := os.ReadFile(tmpPartFile)
							if readErr != nil {
								prog.AbortExternal(tmpPartFile)
								_ = os.Remove(tmpPartFile)
								lastErr = readErr
								continue
							}
							decData, decErr := DecryptAES128CBC(encData, keyCache[seg.KeyURI], seg.KeyIV)
							if decErr != nil {
								prog.AbortExternal(tmpPartFile)
								_ = os.Remove(tmpPartFile)
								lastErr = decErr
								continue
							}
							if writeErr := os.WriteFile(tmpPartFile, decData, 0644); writeErr != nil {
								prog.AbortExternal(tmpPartFile)
								_ = os.Remove(tmpPartFile)
								lastErr = writeErr
								continue
							}
						}
						segSize, valErr := validatePart(tmpPartFile)
						if valErr != nil {
							prog.AbortExternal(tmpPartFile)
							_ = os.Remove(tmpPartFile)
							lastErr = valErr
							continue
						}
						if err := prog.FinishExternal(tmpPartFile, partFile, segSize); err != nil {
							_ = os.Remove(tmpPartFile)
							lastErr = err
							continue
						}
						lastErr = nil
						break
					}

					// Native AES-128 path: fetch with live progress, decrypt, write, validate.
					if seg.KeyMethod == "AES-128" {
						slot := prog.BeginNative(i)
						data, err := fetchBytesWithRangeRetryProgress(downloadCtx, client, segURL, vr.Referer, vr.Headers, seg.ByteRange, limiter, slot)
						if err != nil {
							prog.AbortNative(i)
							lastErr = err
							break
						}
						data, err = DecryptAES128CBC(data, keyCache[seg.KeyURI], seg.KeyIV)
						if err != nil {
							prog.AbortNative(i)
							lastErr = fmt.Errorf("decrypt failed: %w", err)
							continue
						}
						if err := os.WriteFile(tmpPartFile, data, 0644); err != nil {
							prog.AbortNative(i)
							_ = os.Remove(tmpPartFile)
							lastErr = err
							continue
						}
						segSize, valErr := validatePart(tmpPartFile)
						if valErr != nil {
							prog.AbortNative(i)
							_ = os.Remove(tmpPartFile)
							lastErr = valErr
							continue
						}
						if err := prog.FinishNative(i, tmpPartFile, partFile, segSize); err != nil {
							_ = os.Remove(tmpPartFile)
							lastErr = err
							continue
						}
						lastErr = nil
						break
					}

					// Native unencrypted path: stream directly to disk with live progress and idle timeout.
					slot := prog.BeginNative(i)
					retryable, retryWait, err := downloadSegmentToFileAttempt(downloadCtx, client, segURL, vr.Referer, vr.Headers, seg.ByteRange, limiter, tmpPartFile, slot)
					if err != nil {
						prog.AbortNative(i)
						_ = os.Remove(tmpPartFile)
						lastErr = err
						if !retryable {
							break
						}
						if retryWait > waitTime {
							waitTime = retryWait
						}
						continue
					}
					segSize, valErr := validatePart(tmpPartFile)
					if valErr != nil {
						prog.AbortNative(i)
						_ = os.Remove(tmpPartFile)
						lastErr = valErr
						continue
					}
					if err := prog.FinishNative(i, tmpPartFile, partFile, segSize); err != nil {
						_ = os.Remove(tmpPartFile)
						lastErr = err
						continue
					}
					lastErr = nil
					break
				}
				prog.activeWorkers.Add(-1)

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
			}
		})
	}

	wg.Wait()
	stopUI()
	close(errChan)

	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err, ok := <-errChan; ok && err != nil {
		return "", err
	}

	currentBytes, _, _, _ := prog.Snapshot()
	if useANSI {
		fmt.Fprintf(os.Stderr, "\r\033[K[%s] 100.0%% (%d/%d parts) | %s | 0 B/s | Workers: 0\n",
			common.FormatProgressBar(100.0, 20),
			len(segments), len(segments),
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

	var lastMapKey string
	for i, seg := range segments {
		if ctx.Err() != nil {
			_ = finalOut.Close()
			_ = os.Remove(tmpOutputFile)
			return "", ctx.Err()
		}
		if seg.Map != nil {
			mk := mapCacheKey(seg.Map)
			if mk != lastMapKey {
				if _, err := finalOut.Write(mapCache[mk]); err != nil {
					_ = finalOut.Close()
					_ = os.Remove(tmpOutputFile)
					return "", err
				}
				lastMapKey = mk
			}
		}

		partPath := filepath.Join(partsDir, fmt.Sprintf("%05d%s", i, partExt))
		expectedSize, err := validatePart(partPath)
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
		fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", baseName, outputFile)
	}
	return outputFile, nil
}

func isDirectVideoURL(u *url.URL) bool {
	return common.IsDirectMediaURL(u)
}

func downloadDirectVideo(ctx context.Context, client *http.Client, vr *extractor.VideoResult, targetURL *url.URL, opts common.DownloadOptions) (string, bool, error) {
	limiter := common.NewRateLimiter(opts.RateLimit)
	if opts.ToStdout {
		req, err := http.NewRequestWithContext(ctx, "GET", targetURL.String(), nil)
		if err != nil {
			return "", false, err
		}
		applyMediaHeaders(req, vr.Referer, vr.Headers)

		resp, err := client.Do(req)
		if err != nil {
			return "", false, fmt.Errorf("failed to stream direct video: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return "", false, fmt.Errorf("unexpected status %d while streaming to stdout", resp.StatusCode)
		}
		reader := common.NewRateLimitedReader(ctx, resp.Body, limiter)
		if _, err := io.Copy(os.Stdout, reader); err != nil {
			return "", false, fmt.Errorf("failed piping direct video to stdout: %w", err)
		}
		return "-", false, nil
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

	var totalSize int64 = -1
	var resumable bool
	probe, probeErr := common.ProbeRemoteFile(ctx, client, targetURL, vr.Referer, vr.Headers)
	if probeErr == nil {
		if probe.TotalSize > 0 {
			totalSize = probe.TotalSize
		}
		resumable = probe.Resumable
		if !urlHasDirectExt {
			hdr := http.Header{}
			if probe.ContentType != "" {
				hdr.Set("Content-Type", probe.ContentType)
			}
			if probe.DispositionFilename != "" {
				hdr.Set("Content-Disposition", `attachment; filename="`+probe.DispositionFilename+`"`)
			}
			if hdrExt := common.DetectExtFromHeaders(hdr, ""); common.IsDirectMediaExtension(hdrExt) {
				ext = common.SanitizeExtension(hdrExt, "mp4")
				outputFile = filepath.Join(outDir, title+ext)
			}
		}
	}

	if !opts.ForceOverwrites {
		finalExt := resolvedFinalExt(ext, opts)
		if finalExt != ext {
			if existing := existingOutputFile(outDir, title, ext, opts); existing != "" {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
				}
				return existing, true, nil
			}
		} else {
			candTitle := title
			for counter := 1; ; counter++ {
				candidate := filepath.Join(outDir, candTitle+ext)
				stat, err := os.Stat(candidate)
				if os.IsNotExist(err) {
					outputFile = candidate
					title = candTitle
					break
				}
				if err != nil {
					return "", false, fmt.Errorf("failed to inspect output path %s: %w", candidate, err)
				}
				if !stat.IsDir() && stat.Size() > 0 {
					if totalSize > 0 && stat.Size() == totalSize {
						if !opts.Quiet {
							fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", candidate)
						}
						return candidate, true, nil
					}
					if totalSize <= 0 {
						if !opts.Quiet {
							fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", candidate)
						}
						return candidate, true, nil
					}
				}
				candTitle = fmt.Sprintf("%s_%d", vr.Title, counter)
			}
		}
	}

	workerCount := min(max(opts.Threads, 1), common.MaxThreads)
	if workerCount > 1 && resumable && totalSize >= 2<<20 {
		out, err := downloadDirectSegmented(ctx, client, vr, targetURL, outputFile, totalSize, workerCount, limiter, opts)
		if err == nil {
			return out, false, nil
		}
		if !errors.Is(err, errRangeUnsupported) {
			return "", false, err
		}
		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "Server ignored Range requests; falling back to single-stream download.\n")
		}
	}

	out, err := downloadDirectSingle(ctx, client, vr, targetURL, outputFile, totalSize, urlHasDirectExt, title, opts, limiter)
	return out, false, err
}

func downloadDirectSegmented(
	ctx context.Context,
	client *http.Client,
	vr *extractor.VideoResult,
	targetURL *url.URL,
	outputFile string,
	totalSize int64,
	workerCount int,
	limiter *common.RateLimiter,
	opts common.DownloadOptions,
) (string, error) {
	chunkSize := min(max(totalSize/int64(workerCount*2), 1<<20), 8<<20)
	type byteChunk struct {
		index int
		start int64
		end   int64
	}
	var chunks []byteChunk
	for off := int64(0); off < totalSize; off += chunkSize {
		end := min(off+chunkSize-1, totalSize-1)
		chunks = append(chunks, byteChunk{index: len(chunks), start: off, end: end})
	}

	sum := sha256.Sum256([]byte(targetURL.String()))
	partsDir := filepath.Join(filepath.Dir(outputFile), fmt.Sprintf(".%s_%s_parts", filepath.Base(outputFile), hex.EncodeToString(sum[:4])))
	if err := os.MkdirAll(partsDir, 0755); err != nil {
		return "", err
	}

	useANSI := !opts.Quiet && common.AllowProgressANSI(os.Stderr)
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading: %s (%s, %d chunks, %d workers)\n", filepath.Base(outputFile), common.FormatBytes(uint64(totalSize)), len(chunks), workerCount)
	}

	var downloaded uint64
	jobs := make(chan byteChunk, len(chunks))
	for _, ch := range chunks {
		expected := ch.end - ch.start + 1
		partFile := filepath.Join(partsDir, fmt.Sprintf("chunk_%05d.bin", ch.index))
		if stat, err := os.Stat(partFile); err == nil && !stat.IsDir() && stat.Size() == expected {
			atomic.AddUint64(&downloaded, uint64(expected))
			continue
		} else if err == nil {
			_ = os.Remove(partFile)
		}
		jobs <- ch
	}
	close(jobs)

	if pending := len(jobs); pending < workerCount {
		workerCount = pending
	}

	uiCtx, uiCancel := context.WithCancel(ctx)
	var uiWg sync.WaitGroup
	if useANSI {
		uiWg.Go(func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			tracker := newSpeedTracker(2 * time.Second)
			tracker.Add(time.Now(), atomic.LoadUint64(&downloaded))
			for {
				select {
				case <-uiCtx.Done():
					return
				case now := <-ticker.C:
					curr := atomic.LoadUint64(&downloaded)
					speed := tracker.Add(now, curr)
					pct := (float64(curr) / float64(totalSize)) * 100
					fmt.Fprintf(os.Stderr, "\r\033[K[%s] %.1f%% | %s / %s | %s/s",
						common.FormatProgressBar(pct, 20), pct,
						common.FormatBytes(curr), common.FormatBytes(uint64(totalSize)),
						common.FormatBytes(uint64(speed)),
					)
				}
			}
		})
	}

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errChan := make(chan error, max(workerCount, 1))
	var wg sync.WaitGroup

	for range workerCount {
		wg.Go(func() {
			for ch := range jobs {
				if dlCtx.Err() != nil {
					return
				}
				expected := ch.end - ch.start + 1
				partFile := filepath.Join(partsDir, fmt.Sprintf("chunk_%05d.bin", ch.index))
				tmpFile := partFile + ".tmp"
				waitTime := 2 * time.Second
				var lastErr error

				for attempt := 1; attempt <= common.MaxRetries; attempt++ {
					if dlCtx.Err() != nil {
						return
					}
					if attempt > 1 {
						timer := time.NewTimer(waitTime)
						select {
						case <-timer.C:
						case <-dlCtx.Done():
							timer.Stop()
							return
						}
						waitTime *= 2
					}

					reqCtx, reqCancel := context.WithCancel(dlCtx)
					req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL.String(), nil)
					if err != nil {
						reqCancel()
						lastErr = err
						break
					}
					applyMediaHeaders(req, vr.Referer, vr.Headers)
					req.Header.Set("Accept-Encoding", "identity")
					req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", ch.start, ch.end))

					resp, err := client.Do(req)
					if err != nil {
						reqCancel()
						lastErr = err
						continue
					}
					if resp.StatusCode == http.StatusOK {
						resp.Body.Close()
						reqCancel()
						select {
						case errChan <- errRangeUnsupported:
						default:
						}
						cancel()
						return
					}
					if resp.StatusCode != http.StatusPartialContent {
						wait := common.RetryDelay(resp, waitTime)
						retry := common.ShouldRetryStatus(resp.StatusCode)
						statusErr := fmt.Errorf("unexpected status %d for chunk %d", resp.StatusCode, ch.index)
						resp.Body.Close()
						reqCancel()
						lastErr = statusErr
						if !retry {
							break
						}
						waitTime = wait
						continue
					}

					out, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
					if err != nil {
						resp.Body.Close()
						reqCancel()
						lastErr = err
						continue
					}
					itr := newIdleTimeoutReader(resp.Body, reqCancel, segmentIdleTimeout)
					reader := common.NewRateLimitedReader(reqCtx, itr, limiter)
					pr := &progressReader{Reader: reader, counter: &downloaded}
					written, copyErr := io.Copy(out, pr)
					itr.Stop()
					syncErr := out.Sync()
					closeErr := out.Close()
					resp.Body.Close()
					reqCancel()

					if copyErr != nil || syncErr != nil || closeErr != nil || written != expected {
						if written > 0 {
							atomic.AddUint64(&downloaded, ^uint64(written-1))
						}
						_ = os.Remove(tmpFile)
						if itr.TimedOut() && dlCtx.Err() == nil {
							lastErr = fmt.Errorf("chunk %d stalled for %s", ch.index, segmentIdleTimeout)
						} else if copyErr != nil {
							lastErr = copyErr
						} else if syncErr != nil {
							lastErr = syncErr
						} else if closeErr != nil {
							lastErr = closeErr
						} else {
							lastErr = fmt.Errorf("incomplete chunk %d (%d of %d bytes)", ch.index, written, expected)
						}
						continue
					}
					if err := os.Rename(tmpFile, partFile); err != nil {
						_ = os.Remove(tmpFile)
						lastErr = err
						continue
					}
					lastErr = nil
					break
				}

				if lastErr != nil {
					select {
					case errChan <- fmt.Errorf("chunk %d failed: %w", ch.index, lastErr):
					default:
					}
					cancel()
					return
				}
			}
		})
	}
	wg.Wait()
	uiCancel()
	uiWg.Wait()
	close(errChan)

	if err, ok := <-errChan; ok && err != nil {
		if errors.Is(err, errRangeUnsupported) {
			_ = os.RemoveAll(partsDir)
		}
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	tmpOut := outputFile + ".tmp"
	out, err := os.OpenFile(tmpOut, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", err
	}
	for _, ch := range chunks {
		partPath := filepath.Join(partsDir, fmt.Sprintf("chunk_%05d.bin", ch.index))
		in, err := os.Open(partPath)
		if err != nil {
			_ = out.Close()
			_ = os.Remove(tmpOut)
			return "", err
		}
		_, copyErr := io.Copy(out, in)
		_ = in.Close()
		if copyErr != nil {
			_ = out.Close()
			_ = os.Remove(tmpOut)
			return "", copyErr
		}
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpOut)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpOut)
		return "", err
	}
	if err := common.SafeReplaceFile(tmpOut, outputFile); err != nil {
		_ = os.Remove(tmpOut)
		return "", err
	}
	_ = os.RemoveAll(partsDir)

	if useANSI {
		fmt.Fprintf(os.Stderr, "\r\033[K[%s] 100.0%% | %s | 0 B/s\n",
			common.FormatProgressBar(100.0, 20),
			common.FormatBytes(uint64(totalSize)),
		)
	}
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", strings.TrimSuffix(filepath.Base(outputFile), filepath.Ext(outputFile)), outputFile)
	}
	return outputFile, nil
}

func downloadDirectSingle(
	ctx context.Context,
	client *http.Client,
	vr *extractor.VideoResult,
	targetURL *url.URL,
	outputFile string,
	totalSize int64,
	urlHasDirectExt bool,
	title string,
	opts common.DownloadOptions,
	limiter *common.RateLimiter,
) (string, error) {
	partFile := outputFile + ".part"
	useANSI := !opts.Quiet && common.AllowProgressANSI(os.Stderr)
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading: %s\n", title)
	}

	var lastErr error
	waitTime := 2 * time.Second
	var finalBytes uint64

	for attempt := 1; attempt <= common.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if attempt > 1 {
			timer := time.NewTimer(waitTime)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return "", ctx.Err()
			}
			waitTime *= 2
		}

		var startOffset int64
		if stat, err := os.Stat(partFile); err == nil && stat.Size() > 0 {
			startOffset = stat.Size()
		}

		getReq, err := http.NewRequestWithContext(ctx, "GET", targetURL.String(), nil)
		if err != nil {
			return "", err
		}
		applyMediaHeaders(getReq, vr.Referer, vr.Headers)
		if startOffset > 0 {
			getReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", startOffset))
		}

		getResp, err := client.Do(getReq)
		if err != nil {
			lastErr = fmt.Errorf("failed to start download: %w", err)
			continue
		}

		if getResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			_ = getResp.Body.Close()
			if totalSize > 0 && startOffset >= totalSize {
				if err := common.SafeReplaceFile(partFile, outputFile); err == nil {
					if !opts.Quiet {
						fmt.Fprintf(os.Stderr, "File already downloaded: %s\n", outputFile)
					}
					return outputFile, nil
				}
			}
			startOffset = 0
			getReq.Header.Del("Range")
			retryResp, retryErr := client.Do(getReq)
			if retryErr != nil {
				lastErr = fmt.Errorf("failed to restart download: %w", retryErr)
				continue
			}
			getResp = retryResp
		}

		if getResp.StatusCode != http.StatusOK && getResp.StatusCode != http.StatusPartialContent {
			wait := common.RetryDelay(getResp, waitTime)
			retry := common.ShouldRetryStatus(getResp.StatusCode)
			statusErr := fmt.Errorf("unexpected status %d while downloading %s", getResp.StatusCode, targetURL.String())
			_ = getResp.Body.Close()
			if !retry {
				return "", statusErr
			}
			lastErr = statusErr
			waitTime = wait
			continue
		}

		if !urlHasDirectExt && startOffset == 0 {
			if hdrExt := common.DetectExtFromHeaders(getResp.Header, ""); common.IsDirectMediaExtension(hdrExt) {
				ext := common.SanitizeExtension(hdrExt, "mp4")
				outputFile = filepath.Join(opts.OutputDir, title+ext)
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
			_ = getResp.Body.Close()
			return "", fmt.Errorf("failed to open part file: %w", err)
		}

		if totalSize <= 0 && getResp.ContentLength > 0 {
			totalSize = startOffset + getResp.ContentLength
		}

		downloaded := uint64(startOffset)
		bodyReader := common.NewRateLimitedReader(ctx, getResp.Body, limiter)
		pr := &progressReader{Reader: bodyReader, counter: &downloaded}

		uiCtx, uiCancel := context.WithCancel(ctx)
		var uiWg sync.WaitGroup
		if useANSI {
			uiWg.Go(func() {
				ticker := time.NewTicker(250 * time.Millisecond)
				defer ticker.Stop()
				tracker := newSpeedTracker(2 * time.Second)
				tracker.Add(time.Now(), atomic.LoadUint64(&downloaded))
				for {
					select {
					case <-uiCtx.Done():
						return
					case now := <-ticker.C:
						currBytes := atomic.LoadUint64(&downloaded)
						speed := tracker.Add(now, currBytes)
						if totalSize > 0 {
							percent := (float64(currBytes) / float64(totalSize)) * 100.0
							fmt.Fprintf(os.Stderr, "\r\033[K[%s] %.1f%% | %s / %s | %s/s",
								common.FormatProgressBar(percent, 20), percent,
								common.FormatBytes(currBytes), common.FormatBytes(uint64(totalSize)),
								common.FormatBytes(uint64(speed)),
							)
						} else {
							fmt.Fprintf(os.Stderr, "\r\033[K%s | %s/s",
								common.FormatBytes(currBytes), common.FormatBytes(uint64(speed)),
							)
						}
					}
				}
			})
		}

		written, copyErr := io.Copy(out, pr)
		syncErr := out.Sync()
		closeErr := out.Close()
		_ = getResp.Body.Close()
		uiCancel()
		uiWg.Wait()

		if copyErr != nil {
			lastErr = fmt.Errorf("download interrupted: %w", copyErr)
			continue
		}
		if syncErr != nil {
			return "", fmt.Errorf("failed to sync part file: %w", syncErr)
		}
		if closeErr != nil {
			return "", fmt.Errorf("failed to close part file: %w", closeErr)
		}
		if getResp.ContentLength > 0 && !getResp.Uncompressed && written != getResp.ContentLength {
			lastErr = fmt.Errorf("incomplete download (%d of %d bytes)", written, getResp.ContentLength)
			continue
		}

		finalBytes = atomic.LoadUint64(&downloaded)
		lastErr = nil
		break
	}

	if lastErr != nil {
		return "", lastErr
	}
	if err := common.SafeReplaceFile(partFile, outputFile); err != nil {
		return "", fmt.Errorf("failed to finalize file: %w", err)
	}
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
