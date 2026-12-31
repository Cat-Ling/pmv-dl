package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"

	"pmv-dl/internal/common"
	"pmv-dl/internal/downloader"
	"pmv-dl/internal/extractor"
)

const (
	ExitOK          = 0
	ExitError       = 1
	ExitUsage       = 2
	ExitExtraction  = 3
	ExitDependency  = 4
	ExitPartial     = 5
	ExitInterrupted = 130
)

// version is overridden at build time via -ldflags="-X main.version=...".
// When left as "dev", resolveVersion derives it from Go build/VCS metadata.
var version = "dev"

func resolveVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	var rev string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev != "" {
		if len(rev) > 7 {
			rev = rev[:7]
		}
		if dirty {
			return "dev-" + rev + "-dirty"
		}
		return "dev-" + rev
	}
	return "dev"
}

type stringSlice []string

func (s *stringSlice) String() string {
	return strings.Join(*s, ", ")
}

func (s *stringSlice) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type trackedBool struct {
	set   *bool
	value bool
}

func (b *trackedBool) String() string {
	if b.value {
		return "true"
	}
	return "false"
}

func (b *trackedBool) Set(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "1", "t", "true":
		b.value = true
	case "0", "f", "false":
		b.value = false
	default:
		return fmt.Errorf("invalid boolean value %q", s)
	}
	if b.set != nil {
		*b.set = b.value
	}
	return nil
}

func (b *trackedBool) IsBoolFlag() bool { return true }

type boolFlagValue interface {
	flag.Value
	IsBoolFlag() bool
}

// permuteArgs reorders CLI arguments so flags placed after positional URLs
// (e.g. "pmv-dl <url> --cookies-from-browser chrome") are parsed by FlagSet.
func permuteArgs(fs *flag.FlagSet, args []string) []string {
	var flags []string
	var positional []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}

		flags = append(flags, arg)
		trimmed := strings.TrimLeft(arg, "-")
		if strings.Contains(trimmed, "=") {
			continue
		}

		f := fs.Lookup(trimmed)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(boolFlagValue); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}

	return append(flags, positional...)
}

func formatCaps(c extractor.Capability) string {
	var caps []string
	if c&extractor.CapVideo != 0 {
		caps = append(caps, "video")
	}
	if c&extractor.CapShort != 0 {
		caps = append(caps, "short")
	}
	if c&extractor.CapPlaylist != 0 {
		caps = append(caps, "playlist")
	}
	if c&extractor.CapGallery != 0 {
		caps = append(caps, "gallery")
	}
	if c&extractor.CapImage != 0 {
		caps = append(caps, "image")
	}
	if len(caps) == 0 {
		return "none"
	}
	return strings.Join(caps, ",")
}

func printExtractors(w io.Writer) {
	all := extractor.All()
	slices.SortFunc(all, func(a, b extractor.Extractor) int {
		return strings.Compare(a.Name(), b.Name())
	})
	for _, e := range all {
		fmt.Fprintf(w, "%-16s [%-24s] %s\n", e.Name(), formatCaps(e.Capabilities()), e.Description())
	}
}

func printUsage(w io.Writer, ver string) {
	fmt.Fprintf(w, "pmv-dl %s\n", ver)
	fmt.Fprintf(w, "Usage: pmv-dl [flags] <url> [url...]\n\n")

	fmt.Fprintln(w, "General:")
	fmt.Fprintln(w, "  -h, -help                                  Show this help message and exit")
	fmt.Fprintln(w, "  -v, -version                               Print version and exit")
	fmt.Fprintln(w, "  -list-extractors                           List supported extractors and exit")
	fmt.Fprintln(w, "  -q, -quiet                                 Suppress non-error info and progress output")
	fmt.Fprintln(w, "  -o, -output DIR                            Output directory, or '-' for stdout (default .)")
	fmt.Fprintln(w, "  -quality QUALITY                           Target quality: 1080, 720, 480, 360, best, low (default 1080)")
	fmt.Fprintln(w, "  -threads N                                 Concurrent segment/image workers, 1-16 (default 4)")
	fmt.Fprintln(w, "  -download-archive FILE                     Record downloaded URLs and skip items already in FILE")
	fmt.Fprintln(w, "  -force-overwrites                          Re-download and overwrite existing output files")

	fmt.Fprintln(w, "\nNetwork & Authentication:")
	fmt.Fprintln(w, "  -r, -limit-rate RATE                       Max download rate in bytes/s (e.g. 500K, 2M)")
	fmt.Fprintln(w, "  -cookies FILE_OR_STR                       Netscape cookies file path or raw cookie string")
	fmt.Fprintln(w, "  -cookies-from-browser SPEC                 Load cookies from browser (e.g. chrome, firefox, brave:Default)")
	fmt.Fprintln(w, "  -add-header, -header 'Name: Value'         Custom HTTP header (repeatable)")

	fmt.Fprintln(w, "\nDownloader:")
	fmt.Fprintln(w, "  -downloader, -external-downloader SPEC     native, ffmpeg, aria2c, curl, wget, or m3u8:native,http:aria2c")
	fmt.Fprintln(w, "  -downloader-args, -external-downloader-args ARGS")
	fmt.Fprintln(w, "                                             Extra args for external downloader, e.g. 'curl:--limit-rate 500k' (repeatable)")

	fmt.Fprintln(w, "\nPost-processing:")
	fmt.Fprintln(w, "  -x, -extract-audio                         Convert video to audio-only (requires ffmpeg)")
	fmt.Fprintln(w, "  -audio-format FMT                          best, mp3, aac, m4a, opus, flac, wav (default best)")
	fmt.Fprintln(w, "  -audio-quality Q                           0-9 VBR or bitrate like 192k (default 5)")
	fmt.Fprintln(w, "  -remux-video FMT                           Remux without re-encoding: mp4, mkv, mov, webm, ts")
	fmt.Fprintln(w, "  -recode-video FMT                          Re-encode video: mp4, mkv, webm, avi")
	fmt.Fprintln(w, "  -embed-metadata, -add-metadata             Embed metadata into output file")
	fmt.Fprintln(w, "  -embed-thumbnail                           Embed thumbnail as cover art (mp4, m4a, mkv, mp3, flac)")
	fmt.Fprintln(w, "  -k, -keep-video                            Keep intermediate file after post-processing")
	fmt.Fprintln(w, "  -exec CMD                                  Run command on downloaded file ('{}' replaced by file path)")
	fmt.Fprintln(w, "  -postprocessor-args, -ppa ARGS             Extra postprocessor args, e.g. 'ExtractAudio:-b:a 192k' (repeatable)")
	fmt.Fprintln(w, "  -ffmpeg-location PATH                      Path to ffmpeg binary or containing directory")

	fmt.Fprintln(w, "\nPlaylist & Gallery:")
	fmt.Fprintln(w, "  -playlist-items SPEC                       Item indices/ranges, e.g. 1,2,5-8, :5, 3:")
	fmt.Fprintln(w, "  -playlist-start N                          1-based start index (default 1)")
	fmt.Fprintln(w, "  -playlist-end N                            1-based end index, 0 for unlimited (default 0)")
	fmt.Fprintln(w, "  -no-playlist                               Download only the single item when URL references a playlist")
	fmt.Fprintln(w, "  -yes-playlist                              Download full playlist/gallery (overrides -no-playlist)")
	fmt.Fprintln(w, "  -no-images                                 Skip images in galleries")
	fmt.Fprintln(w, "  -images-only                               Download only images in galleries")
}

func classifyErrorCode(err error) int {
	switch {
	case errors.Is(err, common.ErrPartialSuccess):
		return ExitPartial
	case errors.Is(err, common.ErrMissingDependency):
		return ExitDependency
	case errors.Is(err, common.ErrExtraction):
		return ExitExtraction
	default:
		return ExitError
	}
}

func run(ctx context.Context, rawArgs []string, stdout, stderr io.Writer, client *http.Client) int {
	ver := resolveVersion()

	fs := flag.NewFlagSet("pmv-dl", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	var (
		showHelp       bool
		showVersion    bool
		listExtractors bool
		quiet          bool
		outDir         string
		rateLimit      string
	)
	fs.BoolVar(&showHelp, "h", false, "Show help")
	fs.BoolVar(&showHelp, "help", false, "Show help")
	fs.BoolVar(&showVersion, "v", false, "Print version")
	fs.BoolVar(&showVersion, "version", false, "Print version")
	fs.BoolVar(&listExtractors, "list-extractors", false, "List supported extractors")
	fs.BoolVar(&quiet, "q", false, "Suppress non-error info and progress output")
	fs.BoolVar(&quiet, "quiet", false, "Alias for -q")

	fs.StringVar(&outDir, "output", ".", "Directory to save downloads, or '-' for stdout piping")
	fs.StringVar(&outDir, "o", ".", "Alias for -output")

	quality := fs.String("quality", "1080", "Video quality (1080, 720, 480, 360, best, low)")
	threads := fs.Int("threads", common.DefaultThreads, "Number of concurrent segment/image downloads (1-16)")
	downloadArchive := fs.String("download-archive", "", "Record downloaded URLs and skip items already in FILE")
	forceOverwrites := fs.Bool("force-overwrites", false, "Re-download and overwrite existing output files")

	fs.StringVar(&rateLimit, "limit-rate", "", "Maximum download rate in bytes per second (e.g., 500K, 2M)")
	fs.StringVar(&rateLimit, "r", "", "Alias for -limit-rate")

	cookies := fs.String("cookies", "", "Path to Netscape cookies file or raw cookie string")
	cookiesFromBrowser := fs.String("cookies-from-browser", "", "Load cookies from browser")
	var addHeaders stringSlice
	fs.Var(&addHeaders, "add-header", "Custom HTTP header in 'Name: Value' format (repeatable)")
	fs.Var(&addHeaders, "header", "Alias for -add-header")

	var downloaderName string
	fs.StringVar(&downloaderName, "downloader", "native", "Downloader: native, ffmpeg, aria2c, curl, wget, or protocol spec")
	fs.StringVar(&downloaderName, "external-downloader", "native", "Alias for -downloader")

	var downloaderArgs stringSlice
	fs.Var(&downloaderArgs, "downloader-args", "Arguments for external downloader (repeatable)")
	fs.Var(&downloaderArgs, "external-downloader-args", "Alias for -downloader-args")

	var extractAudio bool
	fs.BoolVar(&extractAudio, "x", false, "Extract audio only (requires ffmpeg)")
	fs.BoolVar(&extractAudio, "extract-audio", false, "Alias for -x")

	audioFormat := fs.String("audio-format", "best", "Audio format when -x is used")
	audioQuality := fs.String("audio-quality", "5", "FFmpeg audio quality")
	remuxVideo := fs.String("remux-video", "", "Remux video without re-encoding")
	recodeVideo := fs.String("recode-video", "", "Re-encode video into format")

	var embedMetadata bool
	fs.BoolVar(&embedMetadata, "embed-metadata", false, "Embed metadata into the video file")
	fs.BoolVar(&embedMetadata, "add-metadata", false, "Alias for -embed-metadata")

	embedThumbnail := fs.Bool("embed-thumbnail", false, "Embed thumbnail in the output file")

	var keepVideo bool
	fs.BoolVar(&keepVideo, "k", false, "Keep intermediate file after post-processing")
	fs.BoolVar(&keepVideo, "keep-video", false, "Alias for -k")

	execCmd := fs.String("exec", "", "Execute a command on the downloaded file")

	var postProcArgs stringSlice
	fs.Var(&postProcArgs, "postprocessor-args", "Arguments to pass to postprocessors (repeatable)")
	fs.Var(&postProcArgs, "ppa", "Alias for -postprocessor-args")

	ffmpegLocation := fs.String("ffmpeg-location", "", "Location of ffmpeg binary or containing directory")

	playlistItems := fs.String("playlist-items", "", "Playlist/gallery items to download")
	playlistStart := fs.Int("playlist-start", 1, "Playlist/gallery item to start at")
	playlistEnd := fs.Int("playlist-end", 0, "Playlist/gallery item to end at")

	var (
		noPlaylistFlag  bool
		yesPlaylistFlag bool
		lastPlaylistOpt string
	)
	fs.Var(&trackedBool{set: &noPlaylistFlag}, "no-playlist", "Download only single item")
	fs.Var(&trackedBool{set: &yesPlaylistFlag}, "yes-playlist", "Download full playlist/gallery")

	noImages := fs.Bool("no-images", false, "Skip downloading images in galleries")
	imagesOnly := fs.Bool("images-only", false, "Download only images in galleries")

	permuted := permuteArgs(fs, rawArgs)
	for _, a := range permuted {
		if a == "--" {
			break
		}
		trimmed := strings.TrimLeft(a, "-")
		if before, _, ok := strings.Cut(trimmed, "="); ok {
			trimmed = before
		}
		if trimmed == "no-playlist" || trimmed == "yes-playlist" {
			lastPlaylistOpt = trimmed
		}
	}

	if err := fs.Parse(permuted); err != nil {
		if err == flag.ErrHelp {
			printUsage(stdout, ver)
			return ExitOK
		}
		fmt.Fprintf(stderr, "pmv-dl: %v\n", err)
		return ExitUsage
	}

	if showHelp {
		printUsage(stdout, ver)
		return ExitOK
	}
	if showVersion {
		fmt.Fprintf(stdout, "pmv-dl %s\n", ver)
		return ExitOK
	}
	if listExtractors {
		printExtractors(stdout)
		return ExitOK
	}

	args := fs.Args()
	if len(args) < 1 {
		fmt.Fprintf(stderr, "pmv-dl: usage: pmv-dl [flags] <url> [url...] (version %s)\n", ver)
		return ExitUsage
	}

	if *noImages && *imagesOnly {
		fmt.Fprintln(stderr, "pmv-dl: -no-images and -images-only cannot be used together")
		return ExitUsage
	}

	parsedRate, err := common.ParseRateLimit(rateLimit)
	if err != nil {
		fmt.Fprintf(stderr, "pmv-dl: %v\n", err)
		return ExitUsage
	}

	noPlaylist := noPlaylistFlag
	yesPlaylist := yesPlaylistFlag
	if lastPlaylistOpt == "yes-playlist" && yesPlaylistFlag {
		noPlaylist = false
	} else if lastPlaylistOpt == "no-playlist" && noPlaylistFlag {
		yesPlaylist = false
	}

	toStdout := strings.TrimSpace(outDir) == "-"
	workerCount := min(max(*threads, 1), common.MaxThreads)

	var cleanOutDir string
	if toStdout {
		cleanOutDir = "-"
	} else {
		cleanOutDir = filepath.Clean(outDir)
		if err := os.MkdirAll(cleanOutDir, 0755); err != nil {
			fmt.Fprintf(stderr, "pmv-dl: error: failed to create output directory %s: %v\n", cleanOutDir, err)
			return ExitError
		}
	}

	baseOpts := common.DownloadOptions{
		OutputDir:          cleanOutDir,
		Quality:            *quality,
		Threads:            workerCount,
		PlaylistItems:      *playlistItems,
		PlaylistStart:      *playlistStart,
		PlaylistEnd:        *playlistEnd,
		NoPlaylist:         noPlaylist,
		YesPlaylist:        yesPlaylist,
		NoImages:           *noImages,
		ImagesOnly:         *imagesOnly,
		Cookies:            *cookies,
		CookiesFromBrowser: *cookiesFromBrowser,
		Headers:            addHeaders,
		RateLimit:          parsedRate,
		Downloader:         downloaderName,
		DownloaderArgs:     downloaderArgs,
		ToStdout:           toStdout,
		Quiet:              quiet,
		DownloadArchive:    *downloadArchive,
		ForceOverwrites:    *forceOverwrites,
		ExtractAudio:       extractAudio,
		AudioFormat:        *audioFormat,
		AudioQuality:       *audioQuality,
		RemuxVideo:         *remuxVideo,
		RecodeVideo:        *recodeVideo,
		EmbedMetadata:      embedMetadata,
		EmbedThumbnail:     *embedThumbnail,
		KeepVideo:          keepVideo,
		ExecCmd:            *execCmd,
		PostProcArgs:       postProcArgs,
		FFmpegLocation:     *ffmpegLocation,
	}

	succeeded := 0
	failed := 0
	lastErrCode := ExitOK

	for _, rawArg := range args {
		if ctx.Err() != nil {
			return ExitInterrupted
		}

		rawURL := strings.TrimSpace(rawArg)
		targetURL, err := common.ValidateRemoteURL(rawURL)
		if err != nil {
			fmt.Fprintf(stderr, "pmv-dl: error: invalid URL %q: %v\n", rawURL, err)
			failed++
			lastErrCode = ExitUsage
			continue
		}

		urlClient := client
		if urlClient == nil {
			urlClient, err = common.NewHTTPClient()
			if err != nil {
				fmt.Fprintf(stderr, "pmv-dl: error: failed to initialize HTTP client: %v\n", err)
				return ExitError
			}
		}

		if err := common.ApplyOptionsToClient(urlClient, baseOpts, targetURL); err != nil {
			fmt.Fprintf(stderr, "pmv-dl: warning: %v\n", err)
		}

		extr := extractor.Find(targetURL)
		if extr == nil {
			var supported []string
			for _, e := range extractor.All() {
				supported = append(supported, e.Name())
			}
			slices.Sort(supported)
			fmt.Fprintf(stderr, "pmv-dl: error: no extractor found for %q (available: %s)\n", rawURL, strings.Join(supported, ", "))
			failed++
			lastErrCode = ExitExtraction
			continue
		}

		res, err := extr.Extract(ctx, urlClient, targetURL, baseOpts)
		if err != nil {
			if ctx.Err() != nil {
				return ExitInterrupted
			}
			fmt.Fprintf(stderr, "pmv-dl: error: extraction failed for %s: %v\n", rawURL, err)
			failed++
			lastErrCode = ExitExtraction
			continue
		}

		if err := downloader.Download(ctx, urlClient, res, baseOpts); err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(stderr, "pmv-dl: download aborted.")
				return ExitInterrupted
			}
			code := classifyErrorCode(err)
			if code == ExitPartial {
				fmt.Fprintf(stderr, "pmv-dl: warning: %v\n", err)
				return ExitPartial
			}
			fmt.Fprintf(stderr, "pmv-dl: error: download failed for %s: %v\n", rawURL, err)
			failed++
			if lastErrCode != ExitDependency {
				lastErrCode = code
			}
			continue
		}
		succeeded++
	}

	if failed == 0 {
		return ExitOK
	}
	if succeeded > 0 {
		return ExitPartial
	}
	return lastErrCode
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil)
	if ctx.Err() != nil && code == ExitOK {
		code = ExitInterrupted
	}
	os.Exit(code)
}
