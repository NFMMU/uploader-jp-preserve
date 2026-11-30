package uploaderpage

import (
	"strings"
	"testing"
	"time"

	xhtml "golang.org/x/net/html"
)

func TestExtractUploadedAt(t *testing.T) {
	doc, err := xhtml.Parse(strings.NewReader(`
		<html><body>
			<table><tbody>
				<tr><th>ファイル</th><td>glitch.zip</td></tr>
				<tr><!-- active? --><th>コメント</th><td><strong>グリッチエフェクト</strong></td></tr>
				<tr><th>日時</th><td>2026/08/18 21:35:12</td></tr>
			</tbody></table>
		</body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	got := ExtractUploadedAt(doc)
	want := time.Date(2026, 8, 18, 12, 35, 12, 0, time.UTC)
	if got == nil || !got.Equal(want) {
		t.Fatalf("unexpected uploaded at: %v, want %v", got, want)
	}
}

func TestExtractUploadedAtIgnoresMissingOrInvalidValues(t *testing.T) {
	for name, body := range map[string]string{
		"no row":      `<html><body><table><tr><th>ファイル</th><td>glitch.zip</td></tr></table></body></html>`,
		"invalid row": `<html><body><table><tr><th>日時</th><td>不明</td></tr></table></body></html>`,
		"nil root":    "",
	} {
		t.Run(name, func(t *testing.T) {
			if body == "" {
				if got := ExtractUploadedAt(nil); got != nil {
					t.Fatalf("expected nil, got %v", got)
				}
				return
			}
			doc, err := xhtml.Parse(strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if got := ExtractUploadedAt(doc); got != nil {
				t.Fatalf("expected nil, got %v", got)
			}
		})
	}
}
