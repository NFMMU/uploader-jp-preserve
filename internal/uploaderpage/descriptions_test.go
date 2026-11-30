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
	artifactDescription, fileDescription := ExtractDescriptions(doc, false)
	if artifactDescription != "創作の説明文です。 複数の要素 を含みます。" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
	}
	if fileDescription != "グリッチエフェクト" {
		t.Fatalf("unexpected file description: %q", fileDescription)
	}
}

func TestExtractDescriptionsIgnoresMissingFields(t *testing.T) {
	doc := parse(t, `<html><body><table><tr><th>ファイル</th><td>glitch.zip</td></tr></table></body></html>`)
	artifactDescription, fileDescription := ExtractDescriptions(doc, false)
	if artifactDescription != "" || fileDescription != "" {
		t.Fatalf("expected empty descriptions, got artifact=%q file=%q", artifactDescription, fileDescription)
	}
}

func TestExtractDescriptionsIgnoresCommentWithoutHeading(t *testing.T) {
	doc := parse(t, `<html><body><table><tr><td>コメント</td><td>本文</td></tr></table></body></html>`)
	artifactDescription, fileDescription := ExtractDescriptions(doc, false)
	if artifactDescription != "" || fileDescription != "" {
		t.Fatalf("expected empty descriptions, got artifact=%q file=%q", artifactDescription, fileDescription)
	}
}

func TestExtractDescriptionsSkipsDownloadInstructionLead(t *testing.T) {
	// A file page leads with "…より、…をダウンロードします。" and repeats the
	// uploader's own description in a second "lead" element.
	doc := parse(t, `<html><body>
		<h1 class="lead"><a href="https://uu.getuploader.com/ut_minami/">MINAMI☆の実験場</a> より、<strong>autotama.zip</strong> をダウンロードします。</h1>
		<table><tbody>
			<tr><th>ファイル</th><td>autotama.zip</td></tr>
			<tr><th>コメント</th><td><strong>道ばたオブジェ、２？自動回転エンジン搭載。</strong></td></tr>
		</tbody></table>
		<h3 class="lead">MINAMI☆が必要に迫られて作ったMMDアクセサリをUPする場所です。</h3>
	</body></html>`)
	artifactDescription, fileDescription := ExtractDescriptions(doc, true)
	if artifactDescription != "MINAMI☆が必要に迫られて作ったMMDアクセサリをUPする場所です。" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
	}
	if fileDescription != "道ばたオブジェ、２？自動回転エンジン搭載。" {
		t.Fatalf("unexpected file description: %q", fileDescription)
	}
}

func TestExtractDescriptionsReadsUploaderPageLead(t *testing.T) {
	doc := parse(t, `<html><body>
		<div class="page-header"><h1>MINAMI☆の実験場 <small>uploader.jp</small></h1></div>
		<h2 class="lead">MINAMI☆が必要に迫られて作ったMMDアクセサリをUPする場所です。<br>☆　ご注意　☆</h2>
	</body></html>`)
	artifactDescription, _ := ExtractDescriptions(doc, false)
	if artifactDescription != "MINAMI☆が必要に迫られて作ったMMDアクセサリをUPする場所です。 ☆ ご注意 ☆" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
	}
}

func TestExtractDescriptionsLeavesArtifactEmptyForInstructionOnly(t *testing.T) {
	doc := parse(t, `<html><body><h1 class="lead"><a href="https://uu.getuploader.com/ut_minami/">MINAMI☆の実験場</a> より、<strong>autotama.zip</strong> をダウンロードします。</h1></body></html>`)
	artifactDescription, _ := ExtractDescriptions(doc, true)
	if artifactDescription != "" {
		t.Fatalf("expected empty artifact description, got %q", artifactDescription)
	}
}

func TestExtractDescriptionsKeepsDescriptionAfterInstruction(t *testing.T) {
	// The description repeated on a file page can itself look like an
	// instruction. Only the first instruction is skipped; the next "lead" is
	// kept so the uploader's description is never lost.
	doc := parse(t, `<html><body>
		<h1 class="lead"><a href="https://uu.getuploader.com/ut_minami/">MINAMI☆の実験場</a> より、<strong>autotama.zip</strong> をダウンロードします。</h1>
		<h3 class="lead"><a href="/latest">こちら</a>より<strong>最新版</strong>をダウンロードします。</h3>
	</body></html>`)
	artifactDescription, _ := ExtractDescriptions(doc, true)
	if artifactDescription != "こちら より 最新版 をダウンロードします。" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
	}
}

func TestExtractDescriptionsKeepsFilePageDescriptionMentioningDownloads(t *testing.T) {
	// The phrase alone must not drop a real description: only the instruction's
	// link-and-<strong> structure marks the download sentence.
	doc := parse(t, `<html><body>
		<h1 class="lead"><a href="https://uu.getuploader.com/ut_minami/">MINAMI☆の実験場</a> より、<strong>autotama.zip</strong> をダウンロードします。</h1>
		<h3 class="lead">こちらより最新版をダウンロードします。</h3>
	</body></html>`)
	artifactDescription, _ := ExtractDescriptions(doc, true)
	if artifactDescription != "こちらより最新版をダウンロードします。" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
	}
}

func TestExtractDescriptionsKeepsUploaderPageLeadWithDownloadPhrase(t *testing.T) {
	doc := parse(t, `<html><body><h2 class="lead">こちらより最新版をダウンロードします。</h2></body></html>`)
	artifactDescription, _ := ExtractDescriptions(doc, false)
	if artifactDescription != "こちらより最新版をダウンロードします。" {
		t.Fatalf("unexpected artifact description: %q", artifactDescription)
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
