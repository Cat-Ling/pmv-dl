package common

import (
	"maps"
	"net/url"
	"strings"
)

var blockedRequestHeaders = map[string]bool{
	"range":                     true,
	"if-range":                  true,
	"if-match":                  true,
	"if-none-match":             true,
	"if-modified-since":         true,
	"if-unmodified-since":       true,
	"accept-encoding":           true,
	"content-length":            true,
	"content-type":              true,
	"transfer-encoding":         true,
	"te":                        true,
	"host":                      true,
	"connection":                true,
	"keep-alive":                true,
	"proxy-connection":          true,
	"upgrade":                   true,
	"upgrade-insecure-requests": true,
	"priority":                  true,
}

// OriginFromURL extracts scheme://host[:port] from an HTTP/HTTPS URL, or returns "".
func OriginFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return ""
	}
	return scheme + "://" + u.Host
}

// SanitizeHTTPHeaders removes CR/LF-injected headers, HTTP/2 pseudo-headers,
// and hop-by-hop/framing/range headers that break downloaders or resume requests.
func SanitizeHTTPHeaders(headers map[string]string) map[string]string {
	cleaned := make(map[string]string, len(headers))
	for rawKey, rawVal := range headers {
		key := strings.TrimSpace(rawKey)
		val := strings.TrimSpace(rawVal)
		if key == "" || strings.HasPrefix(key, ":") {
			continue
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(val, "\r\n") {
			continue
		}
		if blockedRequestHeaders[strings.ToLower(key)] {
			continue
		}
		setHeaderCaseInsensitive(cleaned, key, val)
	}
	return cleaned
}

// ComputeSecFetchSite returns "none", "same-origin", "same-site", or "cross-site"
// based on targetURL and referer.
func ComputeSecFetchSite(targetURL *url.URL, referer string) string {
	if targetURL == nil || strings.TrimSpace(referer) == "" {
		return "none"
	}
	refURL, err := url.Parse(strings.TrimSpace(referer))
	if err != nil || refURL.Host == "" {
		return "none"
	}
	tScheme := strings.ToLower(targetURL.Scheme)
	rScheme := strings.ToLower(refURL.Scheme)
	if tScheme == rScheme && strings.EqualFold(targetURL.Host, refURL.Host) {
		return "same-origin"
	}
	if rScheme == "https" && tScheme == "http" {
		return "cross-site"
	}
	if SameRegistrableDomain(targetURL.Hostname(), refURL.Hostname()) {
		return "same-site"
	}
	return "cross-site"
}

// BuildBrowserRequestHeaders assembles CRLF-safe, Origin-enriched, non-contradictory
// browser HTTP headers for outbound media/API requests and external downloaders.
func BuildBrowserRequestHeaders(targetURL *url.URL, baseHeaders map[string]string, referer, cookie string) map[string]string {
	cleaned := SanitizeHTTPHeaders(baseHeaders)

	popCI := func(name string) string {
		for k, v := range cleaned {
			if strings.EqualFold(k, name) {
				delete(cleaned, k)
				return v
			}
		}
		return ""
	}

	ua := popCI("User-Agent")
	if ua == "" {
		ua = UserAgent
	}
	ref := strings.TrimSpace(referer)
	if ref == "" {
		ref = popCI("Referer")
	} else {
		popCI("Referer")
	}
	if strings.ContainsAny(ref, "\r\n") {
		ref = ""
	}
	origin := popCI("Origin")
	if origin == "" && ref != "" {
		origin = OriginFromURL(ref)
	}
	if strings.ContainsAny(origin, "\r\n") {
		origin = ""
	}
	accept := popCI("Accept")
	if accept == "" {
		accept = "*/*"
	}
	lang := popCI("Accept-Language")
	if lang == "" {
		lang = "en-US,en;q=0.9"
	}

	result := map[string]string{
		"User-Agent":      ua,
		"Accept":          accept,
		"Accept-Language": lang,
	}
	if ref != "" {
		result["Referer"] = ref
	}
	if origin != "" {
		result["Origin"] = origin
	}

	hasRefOrOrigin := ref != "" || origin != ""
	for k, v := range cleaned {
		lower := strings.ToLower(k)
		if lower == "sec-fetch-site" && strings.EqualFold(v, "none") && hasRefOrOrigin {
			refForSite := ref
			if refForSite == "" {
				refForSite = origin
			}
			result[k] = ComputeSecFetchSite(targetURL, refForSite)
			continue
		}
		if lower == "sec-fetch-storage-access" && hasRefOrOrigin {
			continue
		}
		result[k] = v
	}

	if cookie != "" && !strings.ContainsAny(cookie, "\r\n") && !hasHeaderCaseInsensitive(result, "Cookie") {
		result["Cookie"] = cookie
	}

	return result
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return make(map[string]string)
	}
	dst := make(map[string]string, len(src))
	maps.Copy(dst, src)
	return dst
}
