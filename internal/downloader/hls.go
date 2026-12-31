package downloader

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/grafov/m3u8"
	"pmv-dl/internal/common"
)

var (
	reURIHeight = regexp.MustCompile(`(?i)(?:^|[_/])(\d{3,4})p\.m3u8`)
	reM3U8Attr  = regexp.MustCompile(`([A-Z0-9-]+)=("([^"]*)"|[^,]*)`)
)

type HLSByteRange struct {
	Offset int64
	Limit  int64
}

type HLSMapSection struct {
	URI       string
	ByteRange *HLSByteRange
}

type ResolvedHLSSegment struct {
	Index     int
	SeqID     uint64
	URI       string
	Duration  float64
	ByteRange *HLSByteRange
	KeyMethod string
	KeyURI    string
	KeyIV     []byte
	Map       *HLSMapSection
}

func DecodeMediaPlaylist(data []byte) (*m3u8.MediaPlaylist, error) {
	segCount := max(uint(bytes.Count(data, []byte("#EXTINF")))+16, 1024)
	pl, err := m3u8.NewMediaPlaylist(segCount, segCount)
	if err != nil {
		return nil, err
	}
	if err := pl.DecodeFrom(bytes.NewReader(data), false); err != nil {
		return nil, err
	}
	return pl, nil
}

func DecodeHLSPlaylist(data []byte) (m3u8.Playlist, m3u8.ListType, error) {
	if bytes.Contains(data, []byte("#EXTINF")) {
		pl, err := DecodeMediaPlaylist(data)
		if err != nil {
			return nil, 0, err
		}
		return pl, m3u8.MEDIA, nil
	}
	return m3u8.DecodeFrom(bytes.NewReader(data), true)
}

func VariantHeight(v *m3u8.Variant) int {
	if v == nil {
		return 0
	}

	var shortSide, longSide int
	parts := strings.Split(v.Resolution, "x")
	if len(parts) == 2 {
		w, errW := strconv.Atoi(parts[0])
		h, errH := strconv.Atoi(parts[1])
		if errW == nil && errH == nil && w > 0 && h > 0 {
			if w < h {
				shortSide, longSide = w, h
			} else {
				shortSide, longSide = h, w
			}
		}
	}

	var uriH int
	if m := reURIHeight.FindStringSubmatch(v.URI); len(m) > 1 {
		if h, err := strconv.Atoi(m[1]); err == nil && h > 0 {
			uriH = h
		}
	}

	if shortSide > 0 && uriH > 0 {
		if uriH == longSide && shortSide < longSide {
			return shortSide
		}
		return uriH
	}
	if shortSide > 0 {
		return shortSide
	}
	return uriH
}

func SelectVariant(variants []*m3u8.Variant, qualityFlag string) *m3u8.Variant {
	var valid []*m3u8.Variant
	for _, v := range variants {
		if v != nil && strings.TrimSpace(v.URI) != "" {
			valid = append(valid, v)
		}
	}
	if len(valid) == 0 {
		return nil
	}

	qualityStr := strings.ToLower(strings.TrimSpace(qualityFlag))
	isBest := qualityStr == "best"
	isWorst := qualityStr == "worst" || qualityStr == "low"

	if isBest {
		best := valid[0]
		for _, v := range valid[1:] {
			vH, bH := VariantHeight(v), VariantHeight(best)
			if vH > bH || (vH == bH && v.Bandwidth > best.Bandwidth) {
				best = v
			}
		}
		return best
	}

	if isWorst {
		worst := valid[0]
		for _, v := range valid[1:] {
			vH, wH := VariantHeight(v), VariantHeight(worst)
			if vH > 0 && wH > 0 {
				if vH < wH || (vH == wH && v.Bandwidth < worst.Bandwidth) {
					worst = v
				}
			} else if v.Bandwidth < worst.Bandwidth {
				worst = v
			}
		}
		return worst
	}

	targetHeight := 1080
	qStr := strings.TrimSuffix(qualityStr, "p")
	if h, err := strconv.Atoi(qStr); err == nil && h > 0 {
		targetHeight = h
	}

	var bestUnder *m3u8.Variant
	var lowestAbove *m3u8.Variant

	for _, v := range valid {
		h := VariantHeight(v)
		if h <= targetHeight {
			if bestUnder == nil {
				bestUnder = v
			} else {
				bH := VariantHeight(bestUnder)
				if h > bH || (h == bH && v.Bandwidth > bestUnder.Bandwidth) {
					bestUnder = v
				}
			}
		} else {
			if lowestAbove == nil {
				lowestAbove = v
			} else {
				lH := VariantHeight(lowestAbove)
				if h < lH || (h == lH && v.Bandwidth < lowestAbove.Bandwidth) {
					lowestAbove = v
				}
			}
		}
	}

	if bestUnder != nil {
		return bestUnder
	}
	if lowestAbove != nil {
		return lowestAbove
	}
	return valid[0]
}

// SelectAudioAlternative picks the best separate AUDIO rendition for variant.
func SelectAudioAlternative(variant *m3u8.Variant) *m3u8.Alternative {
	if variant == nil {
		return nil
	}
	var match *m3u8.Alternative
	for _, alt := range variant.Alternatives {
		if alt == nil || !strings.EqualFold(alt.Type, "AUDIO") || strings.TrimSpace(alt.URI) == "" {
			continue
		}
		if variant.Audio != "" && alt.GroupId != "" && alt.GroupId != variant.Audio {
			continue
		}
		if alt.Default {
			return alt
		}
		if match == nil || (strings.EqualFold(alt.Autoselect, "YES") && !strings.EqualFold(match.Autoselect, "YES")) {
			match = alt
		}
	}
	return match
}

func parseM3U8Attrs(raw string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range reM3U8Attr.FindAllStringSubmatch(raw, -1) {
		k := strings.ToUpper(strings.TrimSpace(m[1]))
		v := m[2]
		if strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) && len(v) >= 2 {
			v = m[3]
		}
		attrs[k] = v
	}
	return attrs
}

func parseByteRangeSpec(spec string) (limit int64, offset int64, hasOffset bool, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, false, errors.New("empty byte range")
	}
	if lenStr, offStr, ok := strings.Cut(spec, "@"); ok {
		l, err := strconv.ParseInt(strings.TrimSpace(lenStr), 10, 64)
		if err != nil || l <= 0 {
			return 0, 0, false, fmt.Errorf("invalid byte range length %q", spec)
		}
		o, err := strconv.ParseInt(strings.TrimSpace(offStr), 10, 64)
		if err != nil || o < 0 {
			return 0, 0, false, fmt.Errorf("invalid byte range offset %q", spec)
		}
		return l, o, true, nil
	}
	l, err := strconv.ParseInt(spec, 10, 64)
	if err != nil || l <= 0 {
		return 0, 0, false, fmt.Errorf("invalid byte range length %q", spec)
	}
	return l, 0, false, nil
}

func parseHexIV(raw string, seqID uint64) ([]byte, error) {
	iv := make([]byte, aes.BlockSize)
	s := strings.TrimSpace(raw)
	if s == "" {
		binary.BigEndian.PutUint64(iv[8:], seqID)
		return iv, nil
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if len(s)%2 == 1 {
		s = "0" + s
	}
	decoded, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid AES-128 IV %q: %w", raw, err)
	}
	if len(decoded) > aes.BlockSize {
		return nil, fmt.Errorf("AES-128 IV exceeds 16 bytes: %q", raw)
	}
	copy(iv[aes.BlockSize-len(decoded):], decoded)
	return iv, nil
}

// ResolveHLSSegments parses RFC 8216 segment state (AES-128 keys/IVs, #EXT-X-MAP
// initialization sections, and #EXT-X-BYTERANGE with implicit offset continuation).
// Live playlists without #EXT-X-ENDLIST are rejected.
func ResolveHLSSegments(data []byte, mediaPl *m3u8.MediaPlaylist) ([]ResolvedHLSSegment, bool, error) {
	if mediaPl == nil {
		return nil, false, errors.New("media playlist is nil")
	}
	if !mediaPl.Closed {
		return nil, false, errors.New("live or incomplete HLS playlists (missing #EXT-X-ENDLIST) are not supported")
	}

	var (
		segments       []ResolvedHLSSegment
		currentKeyMeth = "NONE"
		currentKeyURI  string
		currentKeyIV   string
		currentMap     *HLSMapSection
		pendingRange   *HLSByteRange
		pendingHasOff  bool
		pendingDur     float64
		prevURI        string
		prevEnd        int64
		seqID          = mediaPl.SeqNo
		isFMP4         bool
	)

	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			if v, err := strconv.ParseUint(strings.TrimSpace(line[len("#EXT-X-MEDIA-SEQUENCE:"):]), 10, 64); err == nil {
				seqID = v
			}
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := parseM3U8Attrs(line[len("#EXT-X-KEY:"):])
			meth := strings.ToUpper(strings.TrimSpace(attrs["METHOD"]))
			if meth == "" {
				meth = "NONE"
			}
			if meth != "NONE" && meth != "AES-128" {
				return nil, false, fmt.Errorf("encrypted HLS method %s is not supported natively; use -downloader ffmpeg", meth)
			}
			currentKeyMeth = meth
			if meth == "NONE" {
				currentKeyURI = ""
				currentKeyIV = ""
			} else {
				currentKeyURI = attrs["URI"]
				currentKeyIV = attrs["IV"]
				if currentKeyURI == "" {
					return nil, false, errors.New("AES-128 #EXT-X-KEY is missing URI")
				}
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseM3U8Attrs(line[len("#EXT-X-MAP:"):])
			uri := strings.TrimSpace(attrs["URI"])
			if uri == "" {
				continue
			}
			sec := &HLSMapSection{URI: uri}
			if brStr := attrs["BYTERANGE"]; brStr != "" {
				l, o, _, err := parseByteRangeSpec(brStr)
				if err != nil {
					return nil, false, fmt.Errorf("invalid #EXT-X-MAP BYTERANGE: %w", err)
				}
				sec.ByteRange = &HLSByteRange{Offset: o, Limit: l}
			}
			currentMap = sec
			isFMP4 = true
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			l, o, hasOff, err := parseByteRangeSpec(line[len("#EXT-X-BYTERANGE:"):])
			if err != nil {
				return nil, false, err
			}
			pendingRange = &HLSByteRange{Offset: o, Limit: l}
			pendingHasOff = hasOff
		case strings.HasPrefix(line, "#EXTINF:"):
			durPart := line[len("#EXTINF:"):]
			if d, _, ok := strings.Cut(durPart, ","); ok {
				durPart = d
			}
			if v, err := strconv.ParseFloat(strings.TrimSpace(durPart), 64); err == nil {
				pendingDur = v
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			var br *HLSByteRange
			if pendingRange != nil {
				off := pendingRange.Offset
				if !pendingHasOff {
					if line == prevURI {
						off = prevEnd
					} else {
						off = 0
					}
				}
				br = &HLSByteRange{Offset: off, Limit: pendingRange.Limit}
				prevURI = line
				prevEnd = off + pendingRange.Limit
				pendingRange = nil
				pendingHasOff = false
			} else {
				prevURI = ""
				prevEnd = 0
			}

			var iv []byte
			if currentKeyMeth == "AES-128" {
				var err error
				iv, err = parseHexIV(currentKeyIV, seqID)
				if err != nil {
					return nil, false, err
				}
			}

			var mapCopy *HLSMapSection
			if currentMap != nil {
				mc := *currentMap
				if currentMap.ByteRange != nil {
					bc := *currentMap.ByteRange
					mc.ByteRange = &bc
				}
				mapCopy = &mc
			}

			segments = append(segments, ResolvedHLSSegment{
				Index:     len(segments),
				SeqID:     seqID,
				URI:       line,
				Duration:  pendingDur,
				ByteRange: br,
				KeyMethod: currentKeyMeth,
				KeyURI:    currentKeyURI,
				KeyIV:     iv,
				Map:       mapCopy,
			})
			pendingDur = 0
			seqID++
		}
	}

	if len(segments) == 0 {
		return nil, false, errors.New("no media segments found in playlist")
	}
	return segments, isFMP4, nil
}

// DecodeDataURI decodes an RFC 2397 data: URI into raw bytes.
func DecodeDataURI(uri string) ([]byte, error) {
	if len(uri) < 5 || !strings.EqualFold(uri[:5], "data:") {
		return nil, errors.New("not a data: URI")
	}
	meta, payload, ok := strings.Cut(uri[5:], ",")
	if !ok {
		return nil, errors.New("malformed data: URI missing comma separator")
	}
	if strings.Contains(strings.ToLower(meta), ";base64") {
		return base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return nil, err
	}
	return []byte(decoded), nil
}

// DecryptAES128CBC decrypts AES-128-CBC ciphertext and removes PKCS#7 padding.
func DecryptAES128CBC(ciphertext, key, iv []byte) ([]byte, error) {
	if len(key) != aes.BlockSize {
		return nil, fmt.Errorf("invalid AES-128 key length %d (expected 16)", len(key))
	}
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("invalid AES-128 IV length %d (expected 16)", len(iv))
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("invalid AES-128 ciphertext length %d", len(ciphertext))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ciphertext)

	padLen := int(out[len(out)-1])
	if padLen == 0 || padLen > aes.BlockSize || padLen > len(out) {
		return nil, fmt.Errorf("invalid PKCS#7 padding length %d", padLen)
	}
	for i := len(out) - padLen; i < len(out); i++ {
		if int(out[i]) != padLen {
			return nil, errors.New("invalid PKCS#7 padding")
		}
	}
	return out[:len(out)-padLen], nil
}

func isLikelyHTMLBytes(b []byte) bool {
	trimmed := bytes.ToLower(bytes.TrimSpace(b))
	return bytes.HasPrefix(trimmed, []byte("<!doctype html")) ||
		bytes.HasPrefix(trimmed, []byte("<html")) ||
		bytes.HasPrefix(trimmed, []byte("<head")) ||
		bytes.HasPrefix(trimmed, []byte("<body")) ||
		bytes.HasPrefix(trimmed, []byte("<?xml"))
}

// ValidateFMP4SegmentFile checks that a downloaded fMP4/ISO BMFF segment or init section is valid media,
// rejecting empty files or HTML error pages.
func ValidateFMP4SegmentFile(path string) (int64, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if stat.IsDir() {
		return 0, errors.New("segment path is a directory")
	}
	size := stat.Size()
	if size < 8 {
		return 0, fmt.Errorf("invalid fMP4 segment size %d", size)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var head [64]byte
	n, err := io.ReadFull(f, head[:min(int64(len(head)), size)])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, err
	}
	if isLikelyHTMLBytes(head[:n]) {
		return 0, errors.New("segment appears to be HTML/XML rather than media")
	}
	return size, nil
}

func ValidateTSSegmentFile(path string) (int64, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if stat.IsDir() {
		return 0, errors.New("segment path is a directory")
	}
	size := stat.Size()
	if size < common.MPEGTSPacketSize || size%common.MPEGTSPacketSize != 0 {
		return 0, fmt.Errorf("invalid MPEG-TS segment size %d", size)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var header [1]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return 0, err
	}
	if header[0] != common.MPEGTSSyncByte {
		return 0, fmt.Errorf("missing leading MPEG-TS sync byte (got 0x%02x)", header[0])
	}
	if size > common.MPEGTSPacketSize {
		if _, err := f.ReadAt(header[:], size-common.MPEGTSPacketSize); err != nil {
			return 0, err
		}
		if header[0] != common.MPEGTSSyncByte {
			return 0, fmt.Errorf("missing trailing MPEG-TS sync byte (got 0x%02x)", header[0])
		}
	}
	return size, nil
}

func FetchRangeSample(ctx context.Context, client *http.Client, segURL *url.URL, referer string, headers map[string]string, rangeHeader string, maxBytes int) ([]byte, int64, error) {
	waitTime := time.Second
	var lastErr error

	for attempt := 1; attempt <= common.MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if attempt > 1 {
			select {
			case <-time.After(waitTime):
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
			waitTime *= 2
		}

		reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, segURL.String(), nil)
		if err != nil {
			cancel()
			return nil, 0, err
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
		req.Header.Set("Range", rangeHeader)

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}

		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			retry := common.ShouldRetryStatus(resp.StatusCode)
			statusErr := fmt.Errorf("unexpected status %d", resp.StatusCode)
			resp.Body.Close()
			cancel()
			if !retry {
				return nil, 0, statusErr
			}
			lastErr = statusErr
			continue
		}

		if strings.HasPrefix(rangeHeader, "bytes=-") && resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			cancel()
			return nil, 0, errors.New("server did not honor suffix range request")
		}

		var totalSize int64
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if idx := strings.LastIndex(cr, "/"); idx != -1 {
				if sz, err := strconv.ParseInt(cr[idx+1:], 10, 64); err == nil && sz > 0 {
					totalSize = sz
				}
			}
		} else if resp.ContentLength > 0 {
			totalSize = resp.ContentLength
		}

		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)))
		resp.Body.Close()
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		if len(data) == 0 {
			lastErr = errors.New("empty range sample")
			continue
		}
		return data, totalSize, nil
	}

	return nil, 0, lastErr
}

func FileMatchesSamples(path string, headSample, tailSample []byte, minExpectedSize int64) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	fileSize := info.Size()
	if fileSize < int64(len(headSample))+int64(len(tailSample)) || fileSize < minExpectedSize {
		return false
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	if len(headSample) > 0 {
		buf := make([]byte, len(headSample))
		if _, err := io.ReadFull(f, buf); err != nil || !bytes.Equal(buf, headSample) {
			return false
		}
	}

	if len(tailSample) > 0 {
		buf := make([]byte, len(tailSample))
		if _, err := f.ReadAt(buf, fileSize-int64(len(tailSample))); err != nil || !bytes.Equal(buf, tailSample) {
			return false
		}
	}

	return true
}

func FindExistingMatch(ctx context.Context, client *http.Client, existingFiles []string, chunklistURL *url.URL, validSegments []*m3u8.MediaSegment, referer string, headers map[string]string) (string, error) {
	if len(existingFiles) == 0 || len(validSegments) == 0 {
		return "", nil
	}

	firstSegURL, err := common.ResolveURL(chunklistURL, validSegments[0].URI)
	if err != nil {
		return "", err
	}

	headSample, firstSegSize, err := FetchRangeSample(ctx, client, firstSegURL, referer, headers, fmt.Sprintf("bytes=0-%d", common.ProbeSampleSize-1), common.ProbeSampleSize)
	if err != nil {
		return "", err
	}

	minExpectedSize := firstSegSize
	var tailSample []byte

	if len(validSegments) > 1 {
		lastSegURL, err := common.ResolveURL(chunklistURL, validSegments[len(validSegments)-1].URI)
		if err != nil {
			return "", err
		}
		sample, lastSegSize, err := FetchRangeSample(ctx, client, lastSegURL, referer, headers, fmt.Sprintf("bytes=-%d", common.ProbeSampleSize), common.ProbeSampleSize)
		if err != nil {
			return "", err
		}
		tailSample = sample
		minExpectedSize += lastSegSize
	} else if firstSegSize > common.ProbeSampleSize {
		sample, _, err := FetchRangeSample(ctx, client, firstSegURL, referer, headers, fmt.Sprintf("bytes=-%d", common.ProbeSampleSize), common.ProbeSampleSize)
		if err != nil {
			return "", err
		}
		tailSample = sample
	}

	for _, candidate := range existingFiles {
		if FileMatchesSamples(candidate, headSample, tailSample, minExpectedSize) {
			return candidate, nil
		}
	}
	return "", nil
}
