package uploaderpage

import (
	"strings"
	"testing"

	xhtml "golang.org/x/net/html"
)

func parse(t *testing.T, body string) *xhtml.Node {
	t.Helper()
	doc, err := xhtml.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestExtractDescriptions(t *testing.T) {
	doc := parse(t, `
		<html><body>
			<p class="lead">創作の説明文です。 <em>複数の要素</em> を含みます。</p>
			<table><tbody>
				<tr><th>ファイル</th><td>glitch.zip</td></tr>
				<tr><!-- active? --><th>コメント</th><td><strong>グリッチエフェクト</strong></td></tr>
				<tr><th>オリジナル</th><td>glitch.zip</td></tr>
			</tbody></table>
		</body></html>`)
	artifactDescription, fileDescription := ExtractDescriptions(doc)
	if artifactDescription != "創作の説明文です。 複数の要素 を含みます。" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
	}
	if fileDescription != "グリッチエフェクト" {
		t.Fatalf("unexpected file description: %q", fileDescription)
	}
}

func TestExtractDescriptionsIgnoresMissingFields(t *testing.T) {
	doc := parse(t, `<html><body><table><tr><th>ファイル</th><td>glitch.zip</td></tr></table></body></html>`)
	artifactDescription, fileDescription := ExtractDescriptions(doc)
	if artifactDescription != "" || fileDescription != "" {
		t.Fatalf("expected empty descriptions, got artifact=%q file=%q", artifactDescription, fileDescription)
	}
}

func TestExtractDescriptionsIgnoresCommentWithoutHeading(t *testing.T) {
	doc := parse(t, `<html><body><table><tr><td>コメント</td><td>本文</td></tr></table></body></html>`)
	artifactDescription, fileDescription := ExtractDescriptions(doc)
	if artifactDescription != "" || fileDescription != "" {
		t.Fatalf("expected empty descriptions, got artifact=%q file=%q", artifactDescription, fileDescription)
	}
}

func TestMergeDescriptionsFillsOnlyEmptyValues(t *testing.T) {
	artifact, file := MergeDescriptions("既存の作品説明", "", "新しい作品説明", "新しいファイル説明")
	if artifact != "既存の作品説明" || file != "新しいファイル説明" {
		t.Fatalf("unexpected merge result: artifact=%q file=%q", artifact, file)
	}
}

func TestLimitTextTruncatesToRuneLimit(t *testing.T) {
	value := strings.Repeat("あ", MaxDescriptionRunes+25)
	limited := LimitText(value)
	if got := len([]rune(limited)); got != MaxDescriptionRunes {
		t.Fatalf("expected %d runes, got %d", MaxDescriptionRunes, got)
	}
}
