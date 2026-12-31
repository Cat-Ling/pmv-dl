package common

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const maxFilenameBytes = 200

var (
	reInvalidChr = regexp.MustCompile(`[<>:"/\\|?*]`)
	reWhitespace = regexp.MustCompile(`\s+`)
)

func SanitizeFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == 0 {
			return -1
		}
		return r
	}, name)

	name = reInvalidChr.ReplaceAllString(name, "_")
	name = reWhitespace.ReplaceAllString(name, " ")
	name = strings.Trim(name, " .")

	if runes := []rune(name); len(runes) > maxFilenameBytes {
		name = string(runes[:maxFilenameBytes])
	}
	for len(name) > maxFilenameBytes {
		_, size := utf8.DecodeLastRuneInString(name)
		if size <= 0 {
			name = name[:maxFilenameBytes]
			break
		}
		name = name[:len(name)-size]
	}
	name = strings.Trim(name, " .")

	if name == "" || name == "." || name == ".." {
		return "video"
	}

	stem := strings.ToUpper(strings.SplitN(name, ".", 2)[0])
	switch stem {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		name = "_" + name
	}

	return name
}

func NormalizeString(s string) string {
	return strings.NewReplacer(
		`\u002F`, "/",
		`\u002f`, "/",
		`\/`, "/",
		`\u0026`, "&",
		`&amp;`, "&",
	).Replace(s)
}

func FormatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit && exp < 5; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func FormatProgressBar(percent float64, length int) string {
	if percent < 0 {
		percent = 0
	}
	filled := min(int((percent/100.0)*float64(length)), length)
	return strings.Repeat("█", filled) + strings.Repeat("░", length-filled)
}

// ParsePlaylistIndices parses yt-dlp style playlist item selectors (e.g., "1,2,5-8", "1-5", ":5", "3:").
func ParsePlaylistIndices(spec string, total int, startFlag int, endFlag int) map[int]bool {
	selected := make(map[int]bool)

	if strings.TrimSpace(spec) == "" {
		s := max(startFlag, 1)
		e := total
		if endFlag > 0 && endFlag < total {
			e = endFlag
		}
		for i := s; i <= e; i++ {
			selected[i] = true
		}
		return selected
	}

	parts := strings.SplitSeq(spec, ",")
	for p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(p, "-") {
			rangeParts := strings.SplitN(p, "-", 2)
			startStr, endStr := strings.TrimSpace(rangeParts[0]), strings.TrimSpace(rangeParts[1])
			startVal, err1 := strconv.Atoi(startStr)
			endVal, err2 := strconv.Atoi(endStr)
			if err1 == nil && err2 == nil {
				for i := startVal; i <= endVal; i++ {
					if i >= 1 && i <= total {
						selected[i] = true
					}
				}
			}
		} else if strings.Contains(p, ":") {
			rangeParts := strings.SplitN(p, ":", 2)
			startStr, endStr := strings.TrimSpace(rangeParts[0]), strings.TrimSpace(rangeParts[1])
			sVal := 1
			if startStr != "" {
				if v, err := strconv.Atoi(startStr); err == nil {
					sVal = v
				}
			}
			eVal := total
			if endStr != "" {
				if v, err := strconv.Atoi(endStr); err == nil {
					eVal = v
				}
			}
			for i := sVal; i <= eVal; i++ {
				if i >= 1 && i <= total {
					selected[i] = true
				}
			}
		} else {
			if v, err := strconv.Atoi(p); err == nil {
				if v >= 1 && v <= total {
					selected[v] = true
				}
			}
		}
	}

	if startFlag > 1 || endFlag > 0 {
		for i := range selected {
			if startFlag > 1 && i < startFlag {
				delete(selected, i)
			}
			if endFlag > 0 && i > endFlag {
				delete(selected, i)
			}
		}
	}

	return selected
}

// SplitShellArgs splits a command-line argument string respecting single quotes,
// double quotes, and backslash escapes. Returns an error on unclosed quotes.
func SplitShellArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			inToken = true
			escaped = false
			continue
		}
		if c == '\\' && !inSingle {
			if inDouble && i+1 < len(s) {
				next := s[i+1]
				if next != '"' && next != '\\' && next != '$' && next != '`' {
					cur.WriteByte(c)
					inToken = true
					continue
				}
			}
			escaped = true
			inToken = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			inToken = true
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			inToken = true
			continue
		}
		if !inSingle && !inDouble && (c == ' ' || c == '\t' || c == '\n' || c == '\r') {
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(c)
		inToken = true
	}

	if escaped {
		return nil, fmt.Errorf("trailing backslash in arguments %q", s)
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unclosed quote in arguments %q", s)
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

// FindExecutable locates an executable using an optional custom file or directory path,
// falling back to PATH lookup. Adds .exe on Windows when searching directories.
func FindExecutable(name, customPath string) (string, error) {
	binName := name
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(binName), ".exe") {
		binName += ".exe"
	}

	if customPath != "" {
		if fi, err := os.Stat(customPath); err == nil {
			if !fi.IsDir() {
				return customPath, nil
			}
			for _, candidate := range []string{filepath.Join(customPath, binName), filepath.Join(customPath, name)} {
				if cfi, cerr := os.Stat(candidate); cerr == nil && !cfi.IsDir() {
					return candidate, nil
				}
			}
		}
	}

	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%w: %s executable not found in PATH: %v", ErrMissingDependency, name, err)
	}
	return path, nil
}

// SafeReplaceFile atomically replaces dst with src, falling back to a same-directory
// copy+sync+rename when src and dst live on different filesystems (EXDEV).
func SafeReplaceFile(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}

	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()

	_, copyErr := io.Copy(tmp, in)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if copyErr != nil {
			return copyErr
		}
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Remove(src)
	return nil
}

// IsTerminal reports whether f is connected to a character device (TTY).
func IsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// AllowProgressANSI reports whether ANSI carriage-return progress updates should be emitted to f.
func AllowProgressANSI(f *os.File) bool {
	if !IsTerminal(f) {
		return false
	}
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	return true
}
