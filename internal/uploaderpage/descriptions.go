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
// filePage tells the extractor whether root is a file/download page. Only a file
// page leads with the "…をダウンロードします。" instruction, which must be
// skipped so it is never mistaken for the uploader's description. An uploader
// page keeps its first "lead" even when its text mentions downloading.
func ExtractDescriptions(root *xhtml.Node, filePage bool) (artifactDescription, fileDescription string) {
	if root == nil {
		return "", ""
	}
	// A file page leads with one instruction. Once it is skipped, the next
	// "lead" is the uploader's real description even if it mentions downloads,
	// so the skip is not applied again.
	skippedInstruction := false
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode {
			if artifactDescription == "" && hasClass(node, "lead") {
				switch {
				case filePage && !skippedInstruction && isDownloadInstruction(node):
					skippedInstruction = true
				default:
					artifactDescription = NormalizedText(node)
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

// isDownloadInstruction reports whether a "lead" element is the sentence that
// uploader.jp puts at the top of a file page ("…より、…をダウンロードします。").
// The text pattern alone is not enough: an uploader's description may contain
// the same phrase. The instruction always links the uploader page and names the
// file in <strong>, so require that structure too.
func isDownloadInstruction(node *xhtml.Node) bool {
	text := NormalizedText(node)
	if !strings.Contains(text, "より") || !strings.Contains(text, "をダウンロードします") {
		return false
	}
	return hasDescendantTag(node, "a") && hasDescendantTag(node, "strong")
}

func hasDescendantTag(node *xhtml.Node, tag string) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == xhtml.ElementNode && child.Data == tag {
			return true
		}
		if hasDescendantTag(child, tag) {
			return true
		}
	}
	return false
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
