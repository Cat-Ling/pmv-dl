package downloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

var (
	reISODuration  = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)
	reDashTemplate = regexp.MustCompile(`\$(RepresentationID|Bandwidth|Number|Time)(%0(\d+)d)?\$`)
)

type DASHSegment struct {
	URL    string
	Offset int64
	Limit  int64
}

type DASHRepresentation struct {
	ID        string
	Bandwidth int
	Width     int
	Height    int
	MimeType  string
	Codecs    string
	InitURL   string
	InitRange *HLSByteRange
	Segments  []DASHSegment
	IsAudio   bool
}

type DASHManifest struct {
	Duration float64
	Video    []DASHRepresentation
	Audio    []DASHRepresentation
}

type xmlMPD struct {
	XMLName                   xml.Name    `xml:"MPD"`
	Type                      string      `xml:"type,attr"`
	MediaPresentationDuration string      `xml:"mediaPresentationDuration,attr"`
	BaseURLs                  []string    `xml:"BaseURL"`
	Periods                   []xmlPeriod `xml:"Period"`
}

type xmlPeriod struct {
	Duration       string             `xml:"duration,attr"`
	BaseURLs       []string           `xml:"BaseURL"`
	AdaptationSets []xmlAdaptationSet `xml:"AdaptationSet"`
}

type xmlAdaptationSet struct {
	ContentType       string                 `xml:"contentType,attr"`
	MimeType          string                 `xml:"mimeType,attr"`
	Codecs            string                 `xml:"codecs,attr"`
	Width             int                    `xml:"width,attr"`
	Height            int                    `xml:"height,attr"`
	BaseURLs          []string               `xml:"BaseURL"`
	SegmentTemplate   *xmlSegmentTemplate    `xml:"SegmentTemplate"`
	SegmentList       *xmlSegmentList        `xml:"SegmentList"`
	ContentProtection []xmlContentProtection `xml:"ContentProtection"`
	Representations   []xmlRepresentation    `xml:"Representation"`
}

type xmlRepresentation struct {
	ID                string                 `xml:"id,attr"`
	Bandwidth         int                    `xml:"bandwidth,attr"`
	Width             int                    `xml:"width,attr"`
	Height            int                    `xml:"height,attr"`
	MimeType          string                 `xml:"mimeType,attr"`
	Codecs            string                 `xml:"codecs,attr"`
	BaseURLs          []string               `xml:"BaseURL"`
	SegmentTemplate   *xmlSegmentTemplate    `xml:"SegmentTemplate"`
	SegmentList       *xmlSegmentList        `xml:"SegmentList"`
	SegmentBase       *xmlSegmentBase        `xml:"SegmentBase"`
	ContentProtection []xmlContentProtection `xml:"ContentProtection"`
}

type xmlContentProtection struct {
	SchemeIDURI string `xml:"schemeIdUri,attr"`
}

type xmlSegmentTemplate struct {
	Timescale       int64               `xml:"timescale,attr"`
	Duration        int64               `xml:"duration,attr"`
	StartNumber     *int64              `xml:"startNumber,attr"`
	Initialization  string              `xml:"initialization,attr"`
	Media           string              `xml:"media,attr"`
	SegmentTimeline *xmlSegmentTimeline `xml:"SegmentTimeline"`
}

type xmlSegmentTimeline struct {
	S []xmlTimelineS `xml:"S"`
}

type xmlTimelineS struct {
	T *int64 `xml:"t,attr"`
	D int64  `xml:"d,attr"`
	R int64  `xml:"r,attr"`
}

type xmlSegmentList struct {
	Initialization *xmlInitSection `xml:"Initialization"`
	SegmentURLs    []xmlSegmentURL `xml:"SegmentURL"`
}

type xmlInitSection struct {
	SourceURL string `xml:"sourceURL,attr"`
	Range     string `xml:"range,attr"`
}

type xmlSegmentURL struct {
	Media      string `xml:"media,attr"`
	MediaRange string `xml:"mediaRange,attr"`
}

type xmlSegmentBase struct {
	Initialization *xmlInitSection `xml:"Initialization"`
}

// IsDASHManifest reports whether u or data represents an MPEG-DASH MPD manifest.
func IsDASHManifest(u *url.URL, data []byte) bool {
	if u != nil && strings.EqualFold(common.DetermineExt(u.Path, ""), "mpd") {
		return true
	}
	trimmed := bytes.TrimSpace(data)
	return bytes.Contains(trimmed[:min(len(trimmed), 512)], []byte("<MPD"))
}

func parseISODuration(raw string) float64 {
	m := reISODuration.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return 0
	}
	var total float64
	if m[1] != "" {
		v, _ := strconv.ParseFloat(m[1], 64)
		total += v * 86400
	}
	if m[2] != "" {
		v, _ := strconv.ParseFloat(m[2], 64)
		total += v * 3600
	}
	if m[3] != "" {
		v, _ := strconv.ParseFloat(m[3], 64)
		total += v * 60
	}
	if m[4] != "" {
		v, _ := strconv.ParseFloat(m[4], 64)
		total += v
	}
	return total
}

func parseDashRange(raw string) (*HLSByteRange, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	startStr, endStr, ok := strings.Cut(raw, "-")
	if !ok {
		return nil, fmt.Errorf("invalid DASH byte range %q", raw)
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || start < 0 {
		return nil, fmt.Errorf("invalid DASH byte range start %q", raw)
	}
	end, err := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil || end < start {
		return nil, fmt.Errorf("invalid DASH byte range end %q", raw)
	}
	return &HLSByteRange{Offset: start, Limit: end - start + 1}, nil
}

func resolveDashBaseURL(base *url.URL, candidates []string) (*url.URL, error) {
	if len(candidates) == 0 || strings.TrimSpace(candidates[0]) == "" {
		return base, nil
	}
	return common.ResolveURL(base, strings.TrimSpace(candidates[0]))
}

func expandDashTemplate(tmpl, repID string, bandwidth int, number, timeVal int64) string {
	return reDashTemplate.ReplaceAllStringFunc(tmpl, func(tok string) string {
		m := reDashTemplate.FindStringSubmatch(tok)
		if len(m) < 2 {
			return tok
		}
		var valStr string
		switch m[1] {
		case "RepresentationID":
			return repID
		case "Bandwidth":
			valStr = strconv.Itoa(bandwidth)
		case "Number":
			valStr = strconv.FormatInt(number, 10)
			if m[3] != "" {
				if width, err := strconv.Atoi(m[3]); err == nil && width > 0 {
					return fmt.Sprintf("%0*d", width, number)
				}
			}
		case "Time":
			valStr = strconv.FormatInt(timeVal, 10)
			if m[3] != "" {
				if width, err := strconv.Atoi(m[3]); err == nil && width > 0 {
					return fmt.Sprintf("%0*d", width, timeVal)
				}
			}
		}
		return valStr
	})
}

func mergeSegmentTemplate(parent, child *xmlSegmentTemplate) *xmlSegmentTemplate {
	if parent == nil && child == nil {
		return nil
	}
	out := &xmlSegmentTemplate{}
	if parent != nil {
		*out = *parent
	}
	if child != nil {
		if child.Timescale != 0 {
			out.Timescale = child.Timescale
		}
		if child.Duration != 0 {
			out.Duration = child.Duration
		}
		if child.StartNumber != nil {
			out.StartNumber = child.StartNumber
		}
		if child.Initialization != "" {
			out.Initialization = child.Initialization
		}
		if child.Media != "" {
			out.Media = child.Media
		}
		if child.SegmentTimeline != nil {
			out.SegmentTimeline = child.SegmentTimeline
		}
	}
	return out
}

// ParseDASHManifest parses a static (VOD) MPEG-DASH MPD manifest into video and audio representations.
func ParseDASHManifest(data []byte, manifestURL *url.URL) (*DASHManifest, error) {
	if manifestURL == nil {
		return nil, errors.New("manifest URL is nil")
	}
	var mpd xmlMPD
	if err := xml.Unmarshal(data, &mpd); err != nil {
		return nil, fmt.Errorf("failed to parse DASH MPD: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(mpd.Type), "dynamic") {
		return nil, errors.New("live DASH streams (type=\"dynamic\") are not supported")
	}
	if len(mpd.Periods) == 0 {
		return nil, errors.New("DASH manifest contains no Period elements")
	}

	mpdDur := parseISODuration(mpd.MediaPresentationDuration)
	mpdBase, err := resolveDashBaseURL(manifestURL, mpd.BaseURLs)
	if err != nil {
		return nil, err
	}

	manifest := &DASHManifest{Duration: mpdDur}
	period := mpd.Periods[0]
	periodDur := parseISODuration(period.Duration)
	if periodDur <= 0 {
		periodDur = mpdDur
	}
	periodBase, err := resolveDashBaseURL(mpdBase, period.BaseURLs)
	if err != nil {
		return nil, err
	}

	sawDRM := false
	for _, aset := range period.AdaptationSets {
		asetBase, err := resolveDashBaseURL(periodBase, aset.BaseURLs)
		if err != nil {
			continue
		}
		asetDRM := len(aset.ContentProtection) > 0
		for _, rep := range aset.Representations {
			if asetDRM || len(rep.ContentProtection) > 0 {
				sawDRM = true
				continue
			}

			mimeType := rep.MimeType
			if mimeType == "" {
				mimeType = aset.MimeType
			}
			codecs := rep.Codecs
			if codecs == "" {
				codecs = aset.Codecs
			}
			width := rep.Width
			if width == 0 {
				width = aset.Width
			}
			height := rep.Height
			if height == 0 {
				height = aset.Height
			}

			ct := strings.ToLower(aset.ContentType)
			mt := strings.ToLower(mimeType)
			isAudio := ct == "audio" || strings.HasPrefix(mt, "audio/")
			isVideo := ct == "video" || strings.HasPrefix(mt, "video/") || (height > 0 && !isAudio)
			if !isAudio && !isVideo {
				continue
			}

			repBase, err := resolveDashBaseURL(asetBase, rep.BaseURLs)
			if err != nil {
				continue
			}

			parsed := DASHRepresentation{
				ID:        rep.ID,
				Bandwidth: rep.Bandwidth,
				Width:     width,
				Height:    height,
				MimeType:  mimeType,
				Codecs:    codecs,
				IsAudio:   isAudio,
			}

			tmpl := mergeSegmentTemplate(aset.SegmentTemplate, rep.SegmentTemplate)
			segList := rep.SegmentList
			if segList == nil {
				segList = aset.SegmentList
			}

			switch {
			case tmpl != nil && tmpl.Media != "":
				timescale := tmpl.Timescale
				if timescale <= 0 {
					timescale = 1
				}
				startNum := int64(1)
				if tmpl.StartNumber != nil {
					startNum = *tmpl.StartNumber
				}
				if tmpl.Initialization != "" {
					initRef := expandDashTemplate(tmpl.Initialization, rep.ID, rep.Bandwidth, startNum, 0)
					initURL, err := common.ResolveURL(repBase, initRef)
					if err != nil {
						return nil, err
					}
					parsed.InitURL = initURL.String()
				}
				if tmpl.SegmentTimeline != nil && len(tmpl.SegmentTimeline.S) > 0 {
					var curTime int64
					segNum := startNum
					totalUnits := int64(periodDur * float64(timescale))
					for _, s := range tmpl.SegmentTimeline.S {
						if s.T != nil {
							curTime = *s.T
						}
						if s.D <= 0 {
							continue
						}
						repeat := s.R
						if repeat < 0 {
							if totalUnits > curTime {
								repeat = (totalUnits-curTime+s.D-1)/s.D - 1
							} else {
								repeat = 0
							}
						}
						for i := int64(0); i <= repeat; i++ {
							mediaRef := expandDashTemplate(tmpl.Media, rep.ID, rep.Bandwidth, segNum, curTime)
							segURL, err := common.ResolveURL(repBase, mediaRef)
							if err != nil {
								return nil, err
							}
							parsed.Segments = append(parsed.Segments, DASHSegment{URL: segURL.String()})
							curTime += s.D
							segNum++
						}
					}
				} else if tmpl.Duration > 0 && periodDur > 0 {
					segDurSec := float64(tmpl.Duration) / float64(timescale)
					count := max(int(periodDur/segDurSec+0.999999), 1)
					for i := range count {
						num := startNum + int64(i)
						timeVal := int64(i) * tmpl.Duration
						mediaRef := expandDashTemplate(tmpl.Media, rep.ID, rep.Bandwidth, num, timeVal)
						segURL, err := common.ResolveURL(repBase, mediaRef)
						if err != nil {
							return nil, err
						}
						parsed.Segments = append(parsed.Segments, DASHSegment{URL: segURL.String()})
					}
				}

			case segList != nil && len(segList.SegmentURLs) > 0:
				if segList.Initialization != nil && segList.Initialization.SourceURL != "" {
					initURL, err := common.ResolveURL(repBase, segList.Initialization.SourceURL)
					if err != nil {
						return nil, err
					}
					parsed.InitURL = initURL.String()
					if br, err := parseDashRange(segList.Initialization.Range); err == nil {
						parsed.InitRange = br
					}
				}
				for _, su := range segList.SegmentURLs {
					target := repBase
					if su.Media != "" {
						u, err := common.ResolveURL(repBase, su.Media)
						if err != nil {
							return nil, err
						}
						target = u
					}
					seg := DASHSegment{URL: target.String()}
					if br, err := parseDashRange(su.MediaRange); err != nil {
						return nil, err
					} else if br != nil {
						seg.Offset = br.Offset
						seg.Limit = br.Limit
					}
					parsed.Segments = append(parsed.Segments, seg)
				}

			default:
				if len(rep.BaseURLs) > 0 {
					parsed.Segments = append(parsed.Segments, DASHSegment{URL: repBase.String()})
				}
			}

			if len(parsed.Segments) == 0 {
				continue
			}
			if isAudio {
				manifest.Audio = append(manifest.Audio, parsed)
			} else {
				manifest.Video = append(manifest.Video, parsed)
			}
		}
	}

	if len(manifest.Video) == 0 && len(manifest.Audio) == 0 {
		if sawDRM {
			return nil, errors.New("DRM-protected DASH streams are not supported")
		}
		return nil, errors.New("no playable representations found in DASH manifest")
	}
	return manifest, nil
}

// SelectDASHRepresentation selects the best video representation for quality, or highest-bandwidth audio.
func SelectDASHRepresentation(reps []DASHRepresentation, quality string, isAudio bool) *DASHRepresentation {
	if len(reps) == 0 {
		return nil
	}
	if isAudio {
		best := &reps[0]
		for i := 1; i < len(reps); i++ {
			if reps[i].Bandwidth > best.Bandwidth {
				best = &reps[i]
			}
		}
		return best
	}

	qStr := strings.ToLower(strings.TrimSpace(quality))
	if qStr == "best" {
		best := &reps[0]
		for i := 1; i < len(reps); i++ {
			r := &reps[i]
			if r.Height > best.Height || (r.Height == best.Height && r.Bandwidth > best.Bandwidth) {
				best = r
			}
		}
		return best
	}
	if qStr == "low" || qStr == "worst" {
		worst := &reps[0]
		for i := 1; i < len(reps); i++ {
			r := &reps[i]
			if (r.Height > 0 && worst.Height > 0 && r.Height < worst.Height) ||
				(r.Height == worst.Height && r.Bandwidth < worst.Bandwidth) {
				worst = r
			}
		}
		return worst
	}

	target := 1080
	if h, err := strconv.Atoi(strings.TrimSuffix(qStr, "p")); err == nil && h > 0 {
		target = h
	}
	var bestUnder, lowestAbove *DASHRepresentation
	for i := range reps {
		r := &reps[i]
		if r.Height <= target {
			if bestUnder == nil || r.Height > bestUnder.Height || (r.Height == bestUnder.Height && r.Bandwidth > bestUnder.Bandwidth) {
				bestUnder = r
			}
		} else {
			if lowestAbove == nil || r.Height < lowestAbove.Height || (r.Height == lowestAbove.Height && r.Bandwidth < lowestAbove.Bandwidth) {
				lowestAbove = r
			}
		}
	}
	if bestUnder != nil {
		return bestUnder
	}
	if lowestAbove != nil {
		return lowestAbove
	}
	return &reps[0]
}

// DownloadDASH downloads a VOD MPEG-DASH manifest natively or via ffmpeg.
func DownloadDASH(ctx context.Context, client *http.Client, vr *extractor.VideoResult, manifestURL *url.URL, manifestBytes []byte, opts common.DownloadOptions) (string, error) {
	out, _, err := downloadDASH(ctx, client, vr, manifestURL, manifestBytes, opts)
	return out, err
}

func downloadDASH(ctx context.Context, client *http.Client, vr *extractor.VideoResult, manifestURL *url.URL, manifestBytes []byte, opts common.DownloadOptions) (string, bool, error) {
	ed := SelectDownloader("dash", opts.Downloader)
	if ed == "" {
		ed = "native"
	}
	if !isValidDownloaderName(ed) {
		return "", false, fmt.Errorf("unsupported downloader %q; supported: native, ffmpeg, aria2c, curl, wget", ed)
	}

	if ed == "ffmpeg" {
		if !opts.ToStdout && !opts.ForceOverwrites {
			if existing := existingOutputFile(opts.OutputDir, vr.Title, ".mp4", opts); existing != "" {
				if !opts.Quiet {
					fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
				}
				return existing, true, nil
			}
		}
		argsMap := ParseDownloaderArgs(opts.DownloaderArgs...)
		inputArgs, extraArgs := externalArgsFor(argsMap, ed)
		outputFile := filepath.Join(opts.OutputDir, vr.Title+".mp4")
		extVR := buildExternalVR(client, vr, manifestURL)
		if err := RunFFmpegDownloader(ctx, &extVR, manifestURL.String(), outputFile, opts.ToStdout, inputArgs, extraArgs, opts.FFmpegLocation); err != nil {
			return "", false, err
		}
		if opts.ToStdout {
			return "-", false, nil
		}
		return outputFile, false, nil
	}

	manifest, err := ParseDASHManifest(manifestBytes, manifestURL)
	if err != nil {
		return "", false, err
	}

	vidRep := SelectDASHRepresentation(manifest.Video, opts.Quality, false)
	audRep := SelectDASHRepresentation(manifest.Audio, opts.Quality, true)

	if opts.ToStdout {
		if ed == "aria2c" {
			return "", false, errors.New("aria2c does not support streaming to stdout; use -downloader native, ffmpeg, curl, or wget")
		}
		rep := vidRep
		if rep == nil {
			rep = audRep
		}
		if err := streamDASHRepToStdout(ctx, client, vr, rep, opts); err != nil {
			return "", false, err
		}
		return "-", false, nil
	}

	ext := ".mp4"
	if vidRep == nil && audRep != nil {
		ext = ".m4a"
	}
	if !opts.ForceOverwrites {
		if existing := existingOutputFile(opts.OutputDir, vr.Title, ext, opts); existing != "" {
			if !opts.Quiet {
				fmt.Fprintf(os.Stderr, "Already downloaded: %s\n", existing)
			}
			return existing, true, nil
		}
	}
	outputFile := filepath.Join(opts.OutputDir, vr.Title+ext)
	if !opts.ForceOverwrites {
		outputFile = nextAvailableOutputPath(opts.OutputDir, vr.Title, ext)
	}

	if vidRep != nil && audRep != nil {
		ffmpegBin, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation)
		if err != nil {
			return "", false, err
		}
		vidTmp := filepath.Join(opts.OutputDir, fmt.Sprintf(".%s.dash_video.tmp.mp4", vr.Title))
		audTmp := filepath.Join(opts.OutputDir, fmt.Sprintf(".%s.dash_audio.tmp.m4a", vr.Title))
		defer os.Remove(vidTmp)
		defer os.Remove(audTmp)

		if err := downloadDASHRepToFile(ctx, client, vr, vidRep, vidTmp, ed, opts, "video"); err != nil {
			return "", false, fmt.Errorf("DASH video track failed: %w", err)
		}
		if err := downloadDASHRepToFile(ctx, client, vr, audRep, audTmp, ed, opts, "audio"); err != nil {
			return "", false, fmt.Errorf("DASH audio track failed: %w", err)
		}
		if err := muxVideoAndAudio(ctx, ffmpegBin, vidTmp, audTmp, outputFile); err != nil {
			return "", false, err
		}
		if !opts.Quiet {
			fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", filepath.Base(outputFile), outputFile)
		}
		return outputFile, false, nil
	}

	rep := vidRep
	if rep == nil {
		rep = audRep
	}
	if err := downloadDASHRepToFile(ctx, client, vr, rep, outputFile, ed, opts, "media"); err != nil {
		return "", false, err
	}
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Success: %s saved to %s\n", filepath.Base(outputFile), outputFile)
	}
	return outputFile, false, nil
}

func streamDASHRepToStdout(ctx context.Context, client *http.Client, vr *extractor.VideoResult, rep *DASHRepresentation, opts common.DownloadOptions) error {
	limiter := common.NewRateLimiter(opts.RateLimit)
	if rep.InitURL != "" {
		u, err := common.ValidateRemoteURL(rep.InitURL)
		if err != nil {
			return err
		}
		data, err := fetchBytesWithRangeRetry(ctx, client, u, vr.Referer, vr.Headers, rep.InitRange, limiter)
		if err != nil {
			return err
		}
		if _, err := os.Stdout.Write(data); err != nil {
			return err
		}
	}
	for _, seg := range rep.Segments {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		u, err := common.ValidateRemoteURL(seg.URL)
		if err != nil {
			return err
		}
		var br *HLSByteRange
		if seg.Limit > 0 {
			br = &HLSByteRange{Offset: seg.Offset, Limit: seg.Limit}
		}
		data, err := fetchBytesWithRangeRetry(ctx, client, u, vr.Referer, vr.Headers, br, limiter)
		if err != nil {
			return err
		}
		if _, err := os.Stdout.Write(data); err != nil {
			return err
		}
	}
	return nil
}

func downloadDASHRepToFile(ctx context.Context, client *http.Client, vr *extractor.VideoResult, rep *DASHRepresentation, outputFile, ed string, opts common.DownloadOptions, label string) error {
	workerCount := min(max(opts.Threads, 1), common.MaxThreads)
	limiter := common.NewRateLimiter(opts.RateLimit)
	argsMap := ParseDownloaderArgs(opts.DownloaderArgs...)
	_, extraArgs := externalArgsFor(argsMap, ed)

	var initData []byte
	if rep.InitURL != "" {
		u, err := common.ValidateRemoteURL(rep.InitURL)
		if err != nil {
			return err
		}
		initData, err = fetchBytesWithRangeRetry(ctx, client, u, vr.Referer, vr.Headers, rep.InitRange, limiter)
		if err != nil {
			return fmt.Errorf("failed fetching DASH init segment: %w", err)
		}
	}

	keySum := sha256.Sum256([]byte(rep.ID + "|" + rep.Segments[0].URL))
	partsDir := filepath.Join(filepath.Dir(outputFile), fmt.Sprintf(".%s_%s_%s_parts", filepath.Base(outputFile), label, hex.EncodeToString(keySum[:4])))
	if err := os.MkdirAll(partsDir, 0755); err != nil {
		return err
	}

	useANSI := !opts.Quiet && common.AllowProgressANSI(os.Stderr)
	if !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Downloading DASH %s track (%d segments, %dx%d, Downloader: %s)...\n", label, len(rep.Segments), rep.Width, rep.Height, ed)
	}

	prog := newSegmentProgress(len(rep.Segments))
	jobs := make(chan int, len(rep.Segments))
	for i := range rep.Segments {
		partFile := filepath.Join(partsDir, fmt.Sprintf("%05d.m4s", i))
		if size, err := ValidateFMP4SegmentFile(partFile); err == nil {
			prog.AddPreCompleted(size)
			continue
		} else if !os.IsNotExist(err) {
			_ = os.Remove(partFile)
		}
		jobs <- i
	}
	close(jobs)

	if pending := len(jobs); pending < workerCount {
		workerCount = pending
	}
	var perWorkerRate int64
	if opts.RateLimit > 0 && workerCount > 0 {
		perWorkerRate = max(opts.RateLimit/int64(workerCount), 1024)
	}

	stopUI := prog.StartUI(useANSI)

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errChan := make(chan error, max(workerCount, 1))
	var wg sync.WaitGroup

	for range workerCount {
		wg.Go(func() {
			for i := range jobs {
				if dlCtx.Err() != nil {
					return
				}
				seg := rep.Segments[i]
				segURL, err := common.ValidateRemoteURL(seg.URL)
				if err != nil {
					select {
					case errChan <- err:
					default:
					}
					cancel()
					return
				}
				var br *HLSByteRange
				if seg.Limit > 0 {
					br = &HLSByteRange{Offset: seg.Offset, Limit: seg.Limit}
				}
				partFile := filepath.Join(partsDir, fmt.Sprintf("%05d.m4s", i))
				tmpFile := partFile + ".tmp"
				useExternal := ed != "native" && !(br != nil && (ed == "wget" || ed == "aria2c"))

				var lastErr error
				waitTime := 2 * time.Second

				prog.activeWorkers.Add(1)
			retryLoop:
				for attempt := 1; attempt <= common.MaxRetries; attempt++ {
					if dlCtx.Err() != nil {
						lastErr = dlCtx.Err()
						break
					}
					if attempt > 1 {
						prog.activeWorkers.Add(-1)
						timer := time.NewTimer(waitTime)
						select {
						case <-timer.C:
							prog.activeWorkers.Add(1)
						case <-dlCtx.Done():
							timer.Stop()
							prog.activeWorkers.Add(1)
							lastErr = dlCtx.Err()
							break retryLoop
						}
						waitTime *= 2
					}

					if useExternal {
						extVR := buildExternalVR(client, vr, segURL)
						extArgs := extraArgs
						var dlErr error
						prog.BeginExternal(tmpFile)
						switch ed {
						case "curl":
							if br != nil {
								extArgs = append(append([]string(nil), extraArgs...), "-r", fmt.Sprintf("%d-%d", br.Offset, br.Offset+br.Limit-1))
							}
							dlErr = RunCurlDownloader(dlCtx, &extVR, segURL.String(), tmpFile, false, extArgs, perWorkerRate, true)
						case "wget":
							dlErr = RunWgetDownloader(dlCtx, &extVR, segURL.String(), tmpFile, false, extArgs, perWorkerRate, true)
						case "aria2c":
							dlErr = RunAria2cDownloader(dlCtx, &extVR, segURL.String(), tmpFile, extArgs, perWorkerRate, true)
						}
						if dlErr != nil {
							prog.AbortExternal(tmpFile)
							_ = os.Remove(tmpFile)
							lastErr = dlErr
							continue
						}
						segSize, valErr := ValidateFMP4SegmentFile(tmpFile)
						if valErr != nil {
							prog.AbortExternal(tmpFile)
							_ = os.Remove(tmpFile)
							lastErr = valErr
							continue
						}
						if err := prog.FinishExternal(tmpFile, partFile, segSize); err != nil {
							_ = os.Remove(tmpFile)
							lastErr = err
							continue
						}
						lastErr = nil
						break
					}

					slot := prog.BeginNative(i)
					retryable, retryWait, dlErr := downloadSegmentToFileAttempt(dlCtx, client, segURL, vr.Referer, vr.Headers, br, limiter, tmpFile, slot)
					if dlErr != nil {
						prog.AbortNative(i)
						_ = os.Remove(tmpFile)
						lastErr = dlErr
						if !retryable {
							break
						}
						if retryWait > waitTime {
							waitTime = retryWait
						}
						continue
					}
					stat, statErr := os.Stat(tmpFile)
					if statErr != nil || stat.IsDir() || stat.Size() == 0 {
						prog.AbortNative(i)
						_ = os.Remove(tmpFile)
						if statErr != nil {
							lastErr = statErr
						} else {
							lastErr = errors.New("empty DASH segment downloaded")
						}
						continue
					}
					if err := prog.FinishNative(i, tmpFile, partFile, stat.Size()); err != nil {
						_ = os.Remove(tmpFile)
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
						case errChan <- fmt.Errorf("DASH segment %d failed: %w", i, lastErr):
						default:
						}
					}
					cancel()
					return
				}
			}
		})
	}
	wg.Wait()
	stopUI()
	close(errChan)

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err, ok := <-errChan; ok && err != nil {
		return err
	}

	if useANSI {
		currentBytes, _, _, _ := prog.Snapshot()
		fmt.Fprintf(os.Stderr, "\r\033[K[%s] 100.0%% (%d/%d parts) | %s | 0 B/s | Workers: 0\n",
			common.FormatProgressBar(100.0, 20),
			len(rep.Segments), len(rep.Segments),
			common.FormatBytes(currentBytes),
		)
	}

	tmpOut := outputFile + ".tmp"
	out, err := os.OpenFile(tmpOut, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if len(initData) > 0 {
		if _, err := out.Write(initData); err != nil {
			_ = out.Close()
			_ = os.Remove(tmpOut)
			return err
		}
	}
	for i := range rep.Segments {
		partPath := filepath.Join(partsDir, fmt.Sprintf("%05d.m4s", i))
		in, err := os.Open(partPath)
		if err != nil {
			_ = out.Close()
			_ = os.Remove(tmpOut)
			return err
		}
		_, copyErr := io.Copy(out, in)
		_ = in.Close()
		if copyErr != nil {
			_ = out.Close()
			_ = os.Remove(tmpOut)
			return copyErr
		}
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpOut)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpOut)
		return err
	}
	if err := common.SafeReplaceFile(tmpOut, outputFile); err != nil {
		_ = os.Remove(tmpOut)
		return err
	}
	_ = os.RemoveAll(partsDir)
	return nil
}
