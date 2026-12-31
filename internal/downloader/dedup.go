package downloader

import (
	"bufio"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"pmv-dl/internal/common"
	"pmv-dl/internal/extractor"
)

var archiveMu sync.Mutex

var ephemeralQueryKeys = map[string]bool{
	"from":        true,
	"token":       true,
	"sig":         true,
	"signature":   true,
	"expires":     true,
	"exp":         true,
	"hash":        true,
	"auth":        true,
	"hdnts":       true,
	"policy":      true,
	"key-pair-id": true,
	"st":          true,
	"e":           true,
	"t":           true,
	"ref":         true,
	"referrer":    true,
}

var audioFallbackExts = []string{".m4a", ".opus", ".mp3", ".aac", ".flac", ".wav"}

// ArchiveKeyForURL normalizes a URL into a stable archive key by lowercasing
// the host, cleaning the path, dropping ephemeral/tracking query parameters,
// and sorting remaining query keys deterministically.
func ArchiveKeyForURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return trimmed
	}

	host := strings.ToLower(u.Host)
	cleanPath := u.EscapedPath()
	if cleanPath == "" {
		cleanPath = "/"
	} else {
		cleanPath = path.Clean(cleanPath)
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = "/" + cleanPath
		}
	}

	query := u.Query()
	var keptKeys []string
	for k := range query {
		lk := strings.ToLower(k)
		if ephemeralQueryKeys[lk] || strings.HasPrefix(lk, "utm_") || strings.HasPrefix(lk, "x-amz-") {
			continue
		}
		keptKeys = append(keptKeys, k)
	}
	sort.Strings(keptKeys)

	if len(keptKeys) == 0 {
		return host + cleanPath
	}
	var b strings.Builder
	b.WriteString(host)
	b.WriteString(cleanPath)
	b.WriteByte('?')
	for i, k := range keptKeys {
		vals := query[k]
		sort.Strings(vals)
		for j, v := range vals {
			if i > 0 || j > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

func ArchiveKeyForVideo(vr *extractor.VideoResult) string {
	if vr == nil {
		return ""
	}
	if strings.TrimSpace(vr.PageURL) != "" {
		return ArchiveKeyForURL(vr.PageURL)
	}
	return ArchiveKeyForURL(vr.StreamURL)
}

func ArchiveKeyForImage(ir *extractor.ImageResult) string {
	if ir == nil {
		return ""
	}
	if strings.TrimSpace(ir.PageURL) != "" {
		return ArchiveKeyForURL(ir.PageURL)
	}
	if len(ir.ImageURLs) > 0 {
		return ArchiveKeyForURL(ir.ImageURLs[0])
	}
	return ""
}

func archiveContainsLocked(archivePath, key string) (bool, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == key {
			return true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// ArchiveContains reports whether key is recorded in archivePath.
func ArchiveContains(archivePath, key string) (bool, error) {
	if strings.TrimSpace(archivePath) == "" || strings.TrimSpace(key) == "" {
		return false, nil
	}
	archiveMu.Lock()
	defer archiveMu.Unlock()
	return archiveContainsLocked(archivePath, key)
}

// ArchiveRecord appends key to archivePath if not already present.
func ArchiveRecord(archivePath, key string) error {
	if strings.TrimSpace(archivePath) == "" || strings.TrimSpace(key) == "" {
		return nil
	}
	archiveMu.Lock()
	defer archiveMu.Unlock()

	found, err := archiveContainsLocked(archivePath, key)
	if err != nil {
		return err
	}
	if found {
		return nil
	}

	dir := filepath.Dir(archivePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(key + "\n")
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func normalizeExt(ext string) string {
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		return "." + ext
	}
	return ext
}

func resolvedFinalExt(rawExt string, opts common.DownloadOptions) string {
	ext := normalizeExt(rawExt)
	if opts.ExtractAudio {
		af := normalizeExt(opts.AudioFormat)
		if af != "" && af != ".best" {
			return af
		}
		return ext
	}
	if opts.RecodeVideo != "" {
		return normalizeExt(opts.RecodeVideo)
	}
	if opts.RemuxVideo != "" {
		return normalizeExt(opts.RemuxVideo)
	}
	if ext == ".ts" {
		if _, err := common.FindExecutable("ffmpeg", opts.FFmpegLocation); err == nil {
			return ".mp4"
		}
	}
	return ext
}

func isNonEmptyFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}

func existingOutputFile(outDir, baseTitle, rawExt string, opts common.DownloadOptions) string {
	if opts.ToStdout || opts.ForceOverwrites {
		return ""
	}
	if opts.ExtractAudio && (strings.TrimSpace(opts.AudioFormat) == "" || strings.EqualFold(strings.TrimSpace(opts.AudioFormat), "best")) {
		for _, aext := range audioFallbackExts {
			candidate := filepath.Join(outDir, baseTitle+aext)
			if isNonEmptyFile(candidate) {
				return candidate
			}
		}
		return ""
	}
	finalExt := resolvedFinalExt(rawExt, opts)
	candidate := filepath.Join(outDir, baseTitle+finalExt)
	if isNonEmptyFile(candidate) {
		return candidate
	}
	return ""
}
