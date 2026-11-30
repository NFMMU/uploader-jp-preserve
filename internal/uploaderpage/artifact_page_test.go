package uploaderpage

import "testing"

func TestArtifactPageURLCollapsesDownloadPages(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"stored download path", "/blazeraptor/download/9", "/blazeraptor"},
		{"stored uploader root", "/blazeraptor", "/blazeraptor"},
		{"absolute uu download", "https://uu.getuploader.com/blazeraptor/download/9", "https://uu.getuploader.com/blazeraptor"},
		{"absolute ux download with query", "https://ux.getuploader.com/blazeraptor/download/9?step=2", "https://ux.getuploader.com/blazeraptor"},
		{"absolute uploader.jp download", "https://uploader.jp/blazeraptor/download/9", "https://uploader.jp/blazeraptor"},
		{"absolute uploader.jp uploader page is untouched", "https://uploader.jp/blazeraptor", "https://uploader.jp/blazeraptor"},
		{"other host is untouched", "https://example.com/user/download/9", "https://example.com/user/download/9"},
	}
	for _, tc := range cases {
		if got := ArtifactPageURL(tc.in); got != tc.want {
			t.Errorf("%s: ArtifactPageURL(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestIsFilePageURL(t *testing.T) {
	cases := map[string]bool{
		"https://uu.getuploader.com/ut_minami/download/77":        true,
		"https://uu.getuploader.com/ut_minami/download/77?step=2": true,
		"https://uu.getuploader.com/ut_minami":                    false,
		"https://uu.getuploader.com/ut_minami/":                   false,
		"https://uu.getuploader.com/ut_minami?page=2":             false,
		"/ut_minami/download/9":                                   true,
		"https://uploader.jp/blazeraptor/download/9":              true,
		"https://uploader.jp/blazeraptor":                         false,
		"https://example.com/user/download/9":                     false,
	}
	for raw, want := range cases {
		if got := IsFilePageURL(raw); got != want {
			t.Errorf("IsFilePageURL(%q) = %v, want %v", raw, got, want)
		}
	}
}
