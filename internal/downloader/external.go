package downloader

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

var knownDownloaderArgKeys = map[string]bool{
	"ffmpeg":   true,
	"ffmpeg_i": true,
	"ffmpeg_o": true,
	"aria2c":   true,
	"curl":     true,
	"wget":     true,
	"default":  true,
}

// SelectDownloader chooses an appropriate downloader ("native", "ffmpeg", "aria2c", "curl", "wget")
// based on the stream protocol ("m3u8", "http") and the user's --downloader specification.
// Format can be a simple name like "aria2c" or protocol mapping like "m3u8:native,http:aria2c".
func SelectDownloader(protocol string, spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "native"
	}

	proto := strings.ToLower(strings.TrimSpace(protocol))
	if proto == "https" {
		proto = "http"
	}

	parts := strings.Split(spec, ",")
	defaultDownloader := ""

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if before, after, ok := strings.Cut(part, ":"); ok {
			keys := strings.Split(strings.ToLower(before), "+")
			downloaderName := strings.TrimSpace(strings.ToLower(after))
			for _, k := range keys {
				k = strings.TrimSpace(k)
				if k == proto || (k == "hls" && proto == "m3u8") {
					return downloaderName
				}
				if k == "default" {
					defaultDownloader = downloaderName
				}
			}
		} else {
			defaultDownloader = strings.ToLower(part)
		}
	}

	if defaultDownloader != "" {
		return defaultDownloader
	}
	return "native"
}

// ParseDownloaderArgs parses repeatable --downloader-args specifications into a map
// of downloader name to shell-split arguments. Only known downloader prefixes
// (ffmpeg, ffmpeg_i, ffmpeg_o, aria2c, curl, wget, default) are treated as keys so
// flags containing colons (e.g. "--proxy http://127.0.0.1:8080") stay intact.
func ParseDownloaderArgs(specs ...string) map[string][]string {
	result := make(map[string][]string)
	for _, spec := range specs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}

		name := "default"
		rawArgs := spec
		if before, after, ok := strings.Cut(spec, ":"); ok {
			prefix := strings.TrimSpace(strings.ToLower(before))
			if knownDownloaderArgKeys[prefix] {
				name = prefix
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
		if len(parsed) > 0 {
			result[name] = append(result[name], parsed...)
		}
	}
	return result
}

// FindExecutable locates a binary by checking an optional custom path or looking in PATH.
func FindExecutable(name string, customPath string) (string, error) {
	return common.FindExecutable(name, customPath)
}

func argsContainFlag(args []string, flags ...string) bool {
	for _, a := range args {
		for _, f := range flags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return true
			}
		}
	}
	return false
}

func collectHeaders(vr *extractor.VideoResult) map[string]string {
	out := make(map[string]string)
	if vr == nil {
		return out
	}
	if vr.Referer != "" {
		out["Referer"] = vr.Referer
	}
	for k, v := range vr.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		for existing := range out {
			if strings.EqualFold(existing, k) {
				delete(out, existing)
			}
		}
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func tempPathWithExt(outputFile string) string {
	ext := filepath.Ext(outputFile)
	base := strings.TrimSuffix(outputFile, ext)
	if ext == "" {
		return outputFile + ".part"
	}
	return base + ".part" + ext
}

// RunFFmpegDownloader invokes ffmpeg to download or stream media.
func RunFFmpegDownloader(ctx context.Context, vr *extractor.VideoResult, streamURL string, outputFile string, toStdout bool, inputArgs []string, outputArgs []string, customFFmpeg string) error {
	bin, err := FindExecutable("ffmpeg", customFFmpeg)
	if err != nil {
		return err
	}

	args := []string{"-y", "-hide_banner"}
	headers := collectHeaders(vr)
	if len(headers) > 0 {
		var b strings.Builder
		for k, v := range headers {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
		args = append(args, "-headers", b.String())
	}

	args = append(args, inputArgs...)
	args = append(args, "-i", streamURL, "-c", "copy")
	args = append(args, outputArgs...)

	var cmd *exec.Cmd
	if toStdout {
		args = append(args, "-f", "mpegts", "pipe:1")
		cmd = exec.CommandContext(ctx, bin, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("ffmpeg downloader failed: %w", err)
		}
		return nil
	}

	tmpFile := tempPathWithExt(outputFile)
	args = append(args, tmpFile)
	cmd = exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("ffmpeg downloader failed: %w", err)
	}
	if err := common.SafeReplaceFile(tmpFile, outputFile); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to finalize ffmpeg output: %w", err)
	}
	return nil
}

// RunAria2cDownloader invokes aria2c to download media or a single HLS segment.
func RunAria2cDownloader(ctx context.Context, vr *extractor.VideoResult, streamURL string, outputFile string, extraArgs []string, rateLimit int64, singleSegment bool) error {
	bin, err := FindExecutable("aria2c", "")
	if err != nil {
		return err
	}

	useTemp := !strings.HasSuffix(outputFile, ".tmp")
	targetPath := outputFile
	if useTemp {
		targetPath = outputFile + ".part"
	}

	outDir := filepath.Dir(targetPath)
	outBase := filepath.Base(targetPath)

	var args []string
	if singleSegment {
		args = []string{
			"-x1", "-s1", "-j1",
			"--console-log-level=warn", "--summary-interval=0",
			"--auto-file-renaming=false", "--allow-overwrite=true",
			"-d", outDir, "-o", outBase,
		}
		if !argsContainFlag(extraArgs, "--file-allocation") {
			args = append(args, "--file-allocation=none")
		}
	} else {
		args = []string{
			"-x16", "-s16", "-j16", "--min-split-size=1M",
			"--auto-file-renaming=false", "--allow-overwrite=true",
			"-d", outDir, "-o", outBase,
		}
	}

	if rateLimit > 0 && !argsContainFlag(extraArgs, "--max-download-limit") {
		args = append(args, "--max-download-limit="+strconv.FormatInt(rateLimit, 10))
	}

	for k, v := range collectHeaders(vr) {
		args = append(args, fmt.Sprintf("--header=%s: %s", k, v))
	}

	args = append(args, extraArgs...)
	args = append(args, streamURL)

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = os.Remove(targetPath)
		_ = os.Remove(targetPath + ".aria2")
		return fmt.Errorf("aria2c downloader failed: %w", err)
	}
	if useTemp {
		if err := common.SafeReplaceFile(targetPath, outputFile); err != nil {
			_ = os.Remove(targetPath)
			_ = os.Remove(targetPath + ".aria2")
			return fmt.Errorf("failed to finalize aria2c output: %w", err)
		}
	}
	return nil
}

// RunCurlDownloader invokes curl to download media or stream to stdout.
func RunCurlDownloader(ctx context.Context, vr *extractor.VideoResult, streamURL string, outputFile string, toStdout bool, extraArgs []string, rateLimit int64, quiet bool) error {
	bin, err := FindExecutable("curl", "")
	if err != nil {
		return err
	}

	args := []string{"-f", "-L"}
	useTemp := !toStdout && !strings.HasSuffix(outputFile, ".tmp")
	targetPath := outputFile
	if useTemp {
		targetPath = outputFile + ".part"
	}

	if toStdout {
		args = append(args, "-sS", "-o", "-")
	} else {
		if quiet || !common.AllowProgressANSI(os.Stderr) {
			args = append(args, "-sS")
		} else {
			args = append(args, "--progress-bar")
		}
		args = append(args, "-o", targetPath)
	}

	if rateLimit > 0 && !argsContainFlag(extraArgs, "--limit-rate", "-Y") {
		args = append(args, "--limit-rate", strconv.FormatInt(rateLimit, 10))
	}

	for k, v := range collectHeaders(vr) {
		args = append(args, "-H", fmt.Sprintf("%s: %s", k, v))
	}

	args = append(args, extraArgs...)
	args = append(args, streamURL)

	cmd := exec.CommandContext(ctx, bin, args...)
	if toStdout {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else {
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
	}

	if err := cmd.Run(); err != nil {
		if !toStdout {
			_ = os.Remove(targetPath)
		}
		return fmt.Errorf("curl downloader failed: %w", err)
	}
	if useTemp {
		if err := common.SafeReplaceFile(targetPath, outputFile); err != nil {
			_ = os.Remove(targetPath)
			return fmt.Errorf("failed to finalize curl output: %w", err)
		}
	}
	return nil
}

// RunWgetDownloader invokes wget to download media or stream to stdout.
func RunWgetDownloader(ctx context.Context, vr *extractor.VideoResult, streamURL string, outputFile string, toStdout bool, extraArgs []string, rateLimit int64, quiet bool) error {
	bin, err := FindExecutable("wget", "")
	if err != nil {
		return err
	}

	var args []string
	useTemp := !toStdout && !strings.HasSuffix(outputFile, ".tmp")
	targetPath := outputFile
	if useTemp {
		targetPath = outputFile + ".part"
	}

	if toStdout {
		args = append(args, "-q", "-O", "-")
	} else {
		if quiet || !common.AllowProgressANSI(os.Stderr) {
			args = append(args, "-q")
		} else {
			args = append(args, "-q", "--show-progress")
		}
		args = append(args, "-O", targetPath)
	}

	if rateLimit > 0 && !argsContainFlag(extraArgs, "--limit-rate") {
		args = append(args, "--limit-rate="+strconv.FormatInt(rateLimit, 10))
	}

	for k, v := range collectHeaders(vr) {
		args = append(args, fmt.Sprintf("--header=%s: %s", k, v))
	}

	args = append(args, extraArgs...)
	args = append(args, streamURL)

	cmd := exec.CommandContext(ctx, bin, args...)
	if toStdout {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else {
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
	}

	if err := cmd.Run(); err != nil {
		if !toStdout {
			_ = os.Remove(targetPath)
		}
		return fmt.Errorf("wget downloader failed: %w", err)
	}
	if useTemp {
		if err := common.SafeReplaceFile(targetPath, outputFile); err != nil {
			_ = os.Remove(targetPath)
			return fmt.Errorf("failed to finalize wget output: %w", err)
		}
	}
	return nil
}
