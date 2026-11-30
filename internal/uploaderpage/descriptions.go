// Package uploaderpage extracts the descriptive text that uploader.jp shows for
// an uploader and for each file. Both the node agent (at fetch time) and the
// archive API (when backfilling older records) use these helpers so the two
// paths cannot drift apart.
package uploaderpage

import (
	"strings"

	xhtml "golang.org/x/net/html"
)

// MaxDescriptionRunes caps the text stored for one description. It matches the
// 20,000-rune limit enforced by the catalog metadata API.
const MaxDescriptionRunes = 20_000

// NormalizedText collapses whitespace in the text content of a node.
func NormalizedText(node *xhtml.Node) string {
	return strings.Join(strings.Fields(textContent(node)), " ")
}

// LimitText trims a description and truncates it to MaxDescriptionRunes.
func LimitText(value string) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > MaxDescriptionRunes {
		runes = runes[:MaxDescriptionRunes]
	}
	return string(runes)
}

// MergeDescriptions fills empty values from a later page. The first non-empty
// description wins, matching the order in which uploader pages are read.
func MergeDescriptions(currentArtifact, currentFile, nextArtifact, nextFile string) (string, string) {
	if currentArtifact == "" {
		currentArtifact = nextArtifact
	}
	if currentFile == "" {
		currentFile = nextFile
	}
	return currentArtifact, currentFile
}

// ExtractDescriptions finds the uploader-wide description (the element with
// class "lead") and the per-file comment (the table row headed "コメント").
func ExtractDescriptions(root *xhtml.Node) (artifactDescription, fileDescription string) {
	if root == nil {
		return "", ""
	}
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode {
			if artifactDescription == "" && hasClass(node, "lead") {
				if text := NormalizedText(node); !isDownloadInstruction(text) {
					artifactDescription = text
				}
			}
			if node.Data == "tr" && fileDescription == "" {
				var heading, value string
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					if child.Type != xhtml.ElementNode {
						continue
					}
					switch child.Data {
					case "th":
						heading = NormalizedText(child)
					case "td":
						value = NormalizedText(child)
					}
				}
				if heading == "コメント" {
					fileDescription = value
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return LimitText(artifactDescription), LimitText(fileDescription)
}

// isDownloadInstruction reports whether the "lead" text is the sentence that
// uploader.jp puts at the top of a file page ("…より、…をダウンロードします。").
// The uploader's real description appears in another "lead" element on the same
// page, so the instruction must be skipped instead of stored as the artifact
// description.
func isDownloadInstruction(text string) bool {
	return strings.Contains(text, "より") && strings.Contains(text, "をダウンロードします")
}

func hasClass(node *xhtml.Node, want string) bool {
	for _, className := range strings.Fields(attr(node, "class")) {
		if className == want {
			return true
		}
	}
	return false
}

func textContent(node *xhtml.Node) string {
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return b.String()
}

func attr(node *xhtml.Node, key string) string {
	for _, a := range node.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}
