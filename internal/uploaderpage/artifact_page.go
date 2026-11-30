package uploaderpage

import (
	"net/url"
	"strings"
)

// ArtifactPageURL collapses an uploader.jp file URL to the uploader page that
// carries the uploader's own description. Both the stored relative form and an
// absolute URL are accepted, so callers never fetch a download page when they
// want the uploader page. The download page's leading "lead" is the
// "…をダウンロードします。" instruction, not the description.
func ArtifactPageURL(stored string) string {
	if strings.HasPrefix(stored, "/") {
		parts := strings.Split(strings.Trim(stored, "/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			return "/" + parts[0]
		}
		return stored
	}
	u, err := url.Parse(strings.TrimSpace(stored))
	if err != nil || u.Scheme == "" || u.Hostname() == "" || !isUploaderHost(u.Hostname()) {
		return stored
	}
	segments := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(segments) == 0 || segments[0] == "" {
		return stored
	}
	// Any "download" segment marks a file page. Keep the path before it so an
	// absolute download URL never masquerades as the uploader page.
	for i, segment := range segments {
		if i > 0 && strings.EqualFold(segment, "download") {
			return u.Scheme + "://" + u.Host + "/" + strings.Join(segments[:i], "/")
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host != "ux.getuploader.com" && host != "uu.getuploader.com" {
		return stored
	}
	return u.Scheme + "://" + u.Host + "/" + segments[0]
}

// IsFilePageURL reports whether the URL is an uploader file/download page
// rather than the uploader's own listing page. It lets callers tell
// ExtractDescriptions which page shape it is parsing.
func IsFilePageURL(raw string) bool {
	// Only the path decides. A query string on an uploader root
	// ("/name?page=2") is still the uploader page, not a file page.
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	// Uploader hosts only; a relative stored path has no host and is checked by
	// its segments alone.
	if host := u.Hostname(); host != "" && !isUploaderHost(host) {
		return false
	}
	segments := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	for i, segment := range segments {
		if i > 0 && strings.EqualFold(segment, "download") {
			return true
		}
	}
	return false
}

func isUploaderHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "uploader.jp" ||
		strings.HasSuffix(host, ".uploader.jp") ||
		host == "getuploader.com" ||
		strings.HasSuffix(host, ".getuploader.com")
}
