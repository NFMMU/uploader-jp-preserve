package uploaderpage

import (
	"time"

	xhtml "golang.org/x/net/html"
)

// uploadedAtLayouts covers the date formats seen on uploader.jp download pages.
// The page displays JST even though it does not print a time zone.
var uploadedAtLayouts = []string{
	"2006/01/02 15:04:05",
	"2006/01/02 15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
}

// ExtractUploadedAt reads the upload date from the "日時" row of the download
// details table and returns it in UTC. It returns nil when the row is absent or
// the value cannot be parsed.
func ExtractUploadedAt(root *xhtml.Node) *time.Time {
	if root == nil {
		return nil
	}
	jst := time.FixedZone("JST", 9*60*60)
	var found *time.Time
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if found != nil {
			return
		}
		if node.Type == xhtml.ElementNode && node.Data == "tr" {
			heading, value, ok := rowHeadingAndValue(node)
			if ok && heading == "日時" {
				for _, layout := range uploadedAtLayouts {
					if parsed, err := time.ParseInLocation(layout, value, jst); err == nil {
						utc := parsed.UTC()
						found = &utc
						return
					}
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return found
}

// rowHeadingAndValue returns the text of a table row's <th> and <td>.
func rowHeadingAndValue(row *xhtml.Node) (heading, value string, ok bool) {
	for child := row.FirstChild; child != nil; child = child.NextSibling {
		if child.Type != xhtml.ElementNode {
			continue
		}
		switch child.Data {
		case "th":
			heading = NormalizedText(child)
			ok = true
		case "td":
			value = NormalizedText(child)
			ok = true
		}
	}
	return heading, value, ok
}
