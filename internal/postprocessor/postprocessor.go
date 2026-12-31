package postprocessor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"pmv-dl/internal/common"
)

// MediaInfo contains metadata and current file state for postprocessing.
type MediaInfo struct {
	FilePath     string
	Title        string
	ThumbnailURL string
	Referer      string
	HTTPClient   *http.Client
}

// PostProcessor defines the interface for running post-processing steps.
type PostProcessor interface {
	Name() string
	Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error
}

// RunPipeline executes enabled postprocessors sequentially on the downloaded media.
func RunPipeline(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	if info == nil || info.FilePath == "" || info.FilePath == "-" || opts.ToStdout {
		return nil
	}

	pipeline := []PostProcessor{
		&ExtractAudioPP{},
		&RemuxVideoPP{},
		&RecodeVideoPP{},
		&EmbedMetadataPP{},
		&EmbedThumbnailPP{},
		&ExecPP{},
	}

	for _, pp := range pipeline {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := pp.Run(ctx, info, opts); err != nil {
			return fmt.Errorf("[%s] postprocessing failed: %w", pp.Name(), err)
		}
	}

	return nil
}

func tempFileWithExt(path, label, ext string) string {
	dir := filepath.Dir(path)
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	return filepath.Join(dir, fmt.Sprintf("%s.%s.tmp%s", base, label, ext))
}

func findFFprobe(ffmpegBin, customPath string) (string, error) {
	if ffmpegBin != "" {
		dir := filepath.Dir(ffmpegBin)
		for _, name := range []string{"ffprobe", "ffprobe.exe"} {
			candidate := filepath.Join(dir, name)
			if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
				return candidate, nil
			}
		}
	}
	return common.FindExecutable("ffprobe", customPath)
}

func probeAudioCodec(ctx context.Context, ffmpegBin, customPath, filePath string) string {
	ffprobeBin, err := findFFprobe(ffmpegBin, customPath)
	if err != nil {
		return ""
	}
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		filePath,
	)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if codec := strings.ToLower(strings.TrimSpace(line)); codec != "" {
			return codec
		}
	}
	return ""
}

func bestAudioContainerForCodec(codec string) (ext string, copyOK bool) {
	switch codec {
	case "aac":
		return "m4a", true
	case "opus":
		return "opus", true
	case "mp3":
		return "mp3", true
	case "flac":
		return "flac", true
	case "vorbis":
		return "ogg", true
	case "pcm_s16le", "pcm_s24le", "pcm_s32le":
		return "wav", true
	default:
		return "mp3", false
	}
}

var (
	supportedAudioFormats = map[string]bool{
		"best": true, "mp3": true, "aac": true, "m4a": true, "opus": true, "flac": true, "wav": true,
	}
	supportedRemuxFormats = map[string]bool{
		"mp4": true, "mkv": true, "mov": true, "webm": true, "ts": true,
	}
	supportedRecodeFormats = map[string]bool{
		"mp4": true, "mkv": true, "webm": true, "avi": true,
	}
)

// ExtractAudioPP converts a video into an audio-only file.
type ExtractAudioPP struct{}

func (pp *ExtractAudioPP) Name() string { return "ExtractAudio" }

func (pp *ExtractAudioPP) Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	if !opts.ExtractAudio {
		return nil
	}

	ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
	if err != nil {
		return err
	}

	requested := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(opts.AudioFormat)), ".")
	if requested == "" {
		requested = "best"
	}
	if !supportedAudioFormats[requested] {
		return fmt.Errorf("unsupported audio format %q; supported: best, mp3, aac, m4a, opus, flac, wav", opts.AudioFormat)
	}

	targetExt := requested
	copyCodec := false
	if requested == "best" {
		detected := probeAudioCodec(ctx, ffmpegBin, opts.FFmpegLocation, info.FilePath)
		targetExt, copyCodec = bestAudioContainerForCodec(detected)
	}

	dir := filepath.Dir(info.FilePath)
	base := strings.TrimSuffix(filepath.Base(info.FilePath), filepath.Ext(info.FilePath))
	outAudio := filepath.Join(dir, base+"."+targetExt)
	tmpAudio := tempFileWithExt(info.FilePath, "extract", targetExt)

	fmt.Fprintf(os.Stderr, "[ExtractAudio] Converting %s to %s audio: %s\n", filepath.Base(info.FilePath), targetExt, outAudio)

	args := []string{"-y", "-hide_banner", "-i", info.FilePath, "-vn"}
	if copyCodec {
		args = append(args, "-c:a", "copy")
	} else {
		switch targetExt {
		case "mp3":
			args = append(args, "-c:a", "libmp3lame")
		case "aac":
			args = append(args, "-c:a", "aac", "-f", "adts")
		case "m4a":
			args = append(args, "-c:a", "aac")
		case "opus":
			args = append(args, "-c:a", "libopus")
		case "flac":
			args = append(args, "-c:a", "flac")
		case "wav":
			args = append(args, "-c:a", "pcm_s16le")
		default:
			args = append(args, "-c:a", "libmp3lame")
		}

		if q := strings.TrimSpace(opts.AudioQuality); q != "" && targetExt != "flac" && targetExt != "wav" {
			if strings.HasSuffix(strings.ToLower(q), "k") {
				args = append(args, "-b:a", q)
			} else if targetExt == "opus" {
				// libopus takes bitrate rather than -q:a VBR scale.
				args = append(args, "-b:a", "128k")
			} else {
				args = append(args, "-q:a", q)
			}
		}
	}

	if extra := parsePPA("ExtractAudio", opts.PostProcArgs...); len(extra) > 0 {
		args = append(args, extra...)
	}
	args = append(args, tmpAudio)

	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpAudio)
		return err
	}

	if err := common.SafeReplaceFile(tmpAudio, outAudio); err != nil {
		_ = os.Remove(tmpAudio)
		return err
	}

	if !opts.KeepVideo && info.FilePath != outAudio {
		_ = os.Remove(info.FilePath)
	}

	info.FilePath = outAudio
	return nil
}

// RemuxVideoPP remuxes the video stream into another container format without re-encoding.
type RemuxVideoPP struct{}

func (pp *RemuxVideoPP) Name() string { return "VideoRemuxer" }

func (pp *RemuxVideoPP) Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	if opts.ExtractAudio {
		return nil
	}
	targetExt := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(opts.RemuxVideo)), ".")
	if targetExt == "" {
		return nil
	}
	if !supportedRemuxFormats[targetExt] {
		return fmt.Errorf("unsupported remux format %q; supported: mp4, mkv, mov, webm, ts", opts.RemuxVideo)
	}

	currentExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(info.FilePath), "."))
	if currentExt == targetExt {
		return nil
	}

	ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
	if err != nil {
		return err
	}

	dir := filepath.Dir(info.FilePath)
	base := strings.TrimSuffix(filepath.Base(info.FilePath), filepath.Ext(info.FilePath))
	outRemux := filepath.Join(dir, base+"."+targetExt)
	tmpRemux := tempFileWithExt(info.FilePath, "remux", targetExt)

	fmt.Fprintf(os.Stderr, "[VideoRemuxer] Remuxing %s to %s: %s\n", currentExt, targetExt, outRemux)

	extra := parsePPA("VideoRemuxer", opts.PostProcArgs...)
	isTSSource := currentExt == "ts" || currentExt == "m2ts" || currentExt == "mts"
	useADTSToASC := isTSSource && (targetExt == "mp4" || targetExt == "mov")

	runRemux := func(withBSF bool) error {
		args := []string{"-y", "-hide_banner", "-i", info.FilePath, "-map", "0", "-c", "copy"}
		if withBSF {
			args = append(args, "-bsf:a", "aac_adtstoasc")
		}
		if targetExt == "mp4" || targetExt == "mov" {
			args = append(args, "-movflags", "+faststart")
		}
		if len(extra) > 0 {
			args = append(args, extra...)
		}
		args = append(args, tmpRemux)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}

	err = runRemux(useADTSToASC)
	if err != nil && useADTSToASC {
		_ = os.Remove(tmpRemux)
		err = runRemux(false)
	}
	if err != nil {
		_ = os.Remove(tmpRemux)
		return err
	}

	if err := common.SafeReplaceFile(tmpRemux, outRemux); err != nil {
		_ = os.Remove(tmpRemux)
		return err
	}

	if !opts.KeepVideo && info.FilePath != outRemux {
		_ = os.Remove(info.FilePath)
	}

	info.FilePath = outRemux
	return nil
}

// RecodeVideoPP re-encodes the video into another container format.
type RecodeVideoPP struct{}

func (pp *RecodeVideoPP) Name() string { return "VideoConvertor" }

func (pp *RecodeVideoPP) Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	if opts.ExtractAudio {
		return nil
	}
	targetExt := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(opts.RecodeVideo)), ".")
	if targetExt == "" {
		return nil
	}
	if !supportedRecodeFormats[targetExt] {
		return fmt.Errorf("unsupported recode format %q; supported: mp4, mkv, webm, avi", opts.RecodeVideo)
	}

	currentExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(info.FilePath), "."))
	if currentExt == targetExt {
		return nil
	}

	ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
	if err != nil {
		return err
	}

	dir := filepath.Dir(info.FilePath)
	base := strings.TrimSuffix(filepath.Base(info.FilePath), filepath.Ext(info.FilePath))
	outRecode := filepath.Join(dir, base+"."+targetExt)
	tmpRecode := tempFileWithExt(info.FilePath, "recode", targetExt)

	fmt.Fprintf(os.Stderr, "[VideoConvertor] Re-encoding %s to %s: %s\n", currentExt, targetExt, outRecode)

	args := []string{"-y", "-hide_banner", "-i", info.FilePath}
	switch targetExt {
	case "webm":
		args = append(args, "-c:v", "libvpx-vp9", "-c:a", "libopus")
	case "avi":
		args = append(args, "-c:v", "libxvid", "-c:a", "mp3")
	default:
		args = append(args, "-c:v", "libx264", "-c:a", "aac")
	}

	if extra := parsePPA("VideoConvertor", opts.PostProcArgs...); len(extra) > 0 {
		args = append(args, extra...)
	}
	args = append(args, tmpRecode)

	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpRecode)
		return err
	}

	if err := common.SafeReplaceFile(tmpRecode, outRecode); err != nil {
		_ = os.Remove(tmpRecode)
		return err
	}

	if !opts.KeepVideo && info.FilePath != outRecode {
		_ = os.Remove(info.FilePath)
	}

	info.FilePath = outRecode
	return nil
}

// EmbedMetadataPP embeds video title metadata into the media file.
type EmbedMetadataPP struct{}

func (pp *EmbedMetadataPP) Name() string { return "EmbedMetadata" }

func (pp *EmbedMetadataPP) Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	if !opts.EmbedMetadata || info.Title == "" {
		return nil
	}

	ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
	if err != nil {
		return err
	}

	ext := filepath.Ext(info.FilePath)
	tempFile := tempFileWithExt(info.FilePath, "meta", ext)
	args := []string{
		"-y", "-hide_banner", "-i", info.FilePath,
		"-map", "0",
		"-c", "copy",
		"-metadata", fmt.Sprintf("title=%s", info.Title),
	}

	if extra := parsePPA("EmbedMetadata", opts.PostProcArgs...); len(extra) > 0 {
		args = append(args, extra...)
	}
	args = append(args, tempFile)

	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(tempFile)
		return err
	}

	if err := common.SafeReplaceFile(tempFile, info.FilePath); err != nil {
		_ = os.Remove(tempFile)
		return err
	}

	fmt.Fprintf(os.Stderr, "[EmbedMetadata] Embedded metadata into %s\n", filepath.Base(info.FilePath))
	return nil
}

// EmbedThumbnailPP embeds cover art image into supported containers (mp4, m4a, mkv, mp3, flac).
type EmbedThumbnailPP struct{}

func (pp *EmbedThumbnailPP) Name() string { return "EmbedThumbnail" }

func (pp *EmbedThumbnailPP) Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	if !opts.EmbedThumbnail {
		return nil
	}
	if info.ThumbnailURL == "" {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: no thumbnail URL available for %s; skipping.\n", filepath.Base(info.FilePath))
		return nil
	}

	ext := strings.ToLower(filepath.Ext(info.FilePath))
	switch ext {
	case ".mp4", ".m4a", ".mkv", ".mp3", ".flac":
	default:
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: container %s does not support embedded thumbnails (supported: mp4, m4a, mkv, mp3, flac); skipping.\n", ext)
		return nil
	}

	ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
	if err != nil {
		return err
	}

	thumbReq, err := http.NewRequestWithContext(ctx, http.MethodGet, info.ThumbnailURL, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: invalid thumbnail URL %q: %v\n", info.ThumbnailURL, err)
		return nil
	}
	thumbReq.Header.Set("User-Agent", common.UserAgent)
	if info.Referer != "" {
		thumbReq.Header.Set("Referer", info.Referer)
	}

	client := info.HTTPClient
	if client == nil {
		client, err = common.NewHTTPClient()
		if err != nil {
			fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: failed to initialize HTTP client: %v\n", err)
			return nil
		}
	}

	resp, err := client.Do(thumbReq)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: failed to fetch thumbnail %s: %v\n", info.ThumbnailURL, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: thumbnail fetch returned HTTP %s\n", resp.Status)
		return nil
	}

	thumbData, err := io.ReadAll(io.LimitReader(resp.Body, common.MaxHTMLBytes+1))
	if err != nil || len(thumbData) == 0 {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: failed to read thumbnail data: %v\n", err)
		return nil
	}
	if int64(len(thumbData)) > common.MaxHTMLBytes {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: thumbnail exceeded maximum size of %d bytes\n", common.MaxHTMLBytes)
		return nil
	}

	mimeType := http.DetectContentType(thumbData)
	thumbExt := ".jpg"
	switch {
	case strings.Contains(mimeType, "png"):
		thumbExt = ".png"
		mimeType = "image/png"
	case strings.Contains(mimeType, "webp"):
		thumbExt = ".webp"
		mimeType = "image/webp"
	default:
		mimeType = "image/jpeg"
	}

	thumbFile := info.FilePath + ".thumb" + thumbExt
	if err := os.WriteFile(thumbFile, thumbData, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: failed to write temporary thumbnail: %v\n", err)
		return nil
	}
	defer os.Remove(thumbFile)

	tempFile := tempFileWithExt(info.FilePath, "thumb", ext)
	var args []string
	switch ext {
	case ".mp4", ".m4a":
		args = []string{
			"-y", "-hide_banner", "-i", info.FilePath, "-i", thumbFile,
			"-map", "0", "-map", "1",
			"-c", "copy",
			"-c:v:1", "mjpeg",
			"-disposition:v:1", "attached_pic",
		}
		if ext == ".m4a" {
			args = []string{
				"-y", "-hide_banner", "-i", info.FilePath, "-i", thumbFile,
				"-map", "0", "-map", "1",
				"-c", "copy",
				"-c:v", "mjpeg",
				"-disposition:v:0", "attached_pic",
			}
		}
	case ".mp3":
		args = []string{
			"-y", "-hide_banner", "-i", info.FilePath, "-i", thumbFile,
			"-map", "0", "-map", "1",
			"-c", "copy",
			"-c:v", "mjpeg",
			"-id3v2_version", "3",
			"-metadata:s:v", "title=Album cover",
			"-metadata:s:v", "comment=Cover (front)",
		}
	case ".flac":
		args = []string{
			"-y", "-hide_banner", "-i", info.FilePath, "-i", thumbFile,
			"-map", "0", "-map", "1",
			"-c", "copy",
			"-c:v", "mjpeg",
			"-disposition:v", "attached_pic",
		}
	case ".mkv":
		args = []string{
			"-y", "-hide_banner", "-i", info.FilePath,
			"-attach", thumbFile,
			"-metadata:s:t", "mimetype=" + mimeType,
			"-c", "copy",
		}
	}

	if extra := parsePPA("EmbedThumbnail", opts.PostProcArgs...); len(extra) > 0 {
		args = append(args, extra...)
	}
	args = append(args, tempFile)

	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(tempFile)
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: ffmpeg failed to embed thumbnail into %s: %v\n", filepath.Base(info.FilePath), err)
		return nil
	}

	if err := common.SafeReplaceFile(tempFile, info.FilePath); err != nil {
		_ = os.Remove(tempFile)
		fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Warning: failed to finalize thumbnail embed: %v\n", err)
		return nil
	}

	fmt.Fprintf(os.Stderr, "[EmbedThumbnail] Embedded thumbnail into %s\n", filepath.Base(info.FilePath))
	return nil
}

// ExecPP executes a user-supplied command with `{}` replaced by the quoted media file path.
type ExecPP struct{}

func (pp *ExecPP) Name() string { return "Exec" }

func (pp *ExecPP) Run(ctx context.Context, info *MediaInfo, opts common.DownloadOptions) error {
	rawCmd := strings.TrimSpace(opts.ExecCmd)
	if rawCmd == "" {
		return nil
	}

	quoted := quoteShell(info.FilePath)
	var parsedCmd string
	if strings.Contains(rawCmd, "{}") {
		parsedCmd = strings.ReplaceAll(rawCmd, "{}", quoted)
	} else {
		parsedCmd = rawCmd + " " + quoted
	}

	fmt.Fprintf(os.Stderr, "[Exec] Executing: %s\n", parsedCmd)

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", parsedCmd)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", parsedCmd)
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	return cmd.Run()
}

func parsePPA(ppName string, ppaSpecs ...string) []string {
	var out []string
	for _, ppaSpec := range ppaSpecs {
		ppaSpec = strings.TrimSpace(ppaSpec)
		if ppaSpec == "" {
			continue
		}

		rawArgs := ppaSpec
		if before, after, ok := strings.Cut(ppaSpec, ":"); ok {
			prefix := strings.TrimSpace(before)
			if isPPKey(prefix) {
				if !strings.EqualFold(prefix, ppName) && !strings.EqualFold(prefix, "ffmpeg") && !strings.EqualFold(prefix, "default") {
					continue
				}
				rawArgs = strings.TrimSpace(after)
			}
		}
		if rawArgs == "" {
			continue
		}

		parsed, err := common.SplitShellArgs(rawArgs)
		if err != nil {
			parsed = strings.Fields(rawArgs)
		}
		out = append(out, parsed...)
	}
	return out
}

func isPPKey(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '+') {
			return false
		}
	}
	return true
}

func quoteShell(s string) string {
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
