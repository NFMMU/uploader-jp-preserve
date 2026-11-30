package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/nfmmu/uploader-archive/internal/uploaderpage"
)

const (
	uploaderFetcherVersion          = "2026-11-30-uploaded-at-1"
	maxAgentUploaderHTMLBytes       = 8 << 20
	maxAgentSourceBytes       int64 = 5 << 30
	// uploaderArtifactDescriptionTimeout bounds the extra uploader-page request
	// so a hanging description page never delays the file download itself.
	uploaderArtifactDescriptionTimeout = 20 * time.Second
)

type fetchedUploaderFile struct {
	Body                io.ReadCloser
	Filename            string
	MediaType           string
	ArtifactDescription string
	FileDescription     string
	UploadedAt          *time.Time
	Size                int64
	FinalURL            string
}

type uploaderForm struct {
	Action             string
	Method             string
	Values             url.Values
	PasswordFieldNames []string
}

func validateAgentUploaderURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || (u.Port() != "" && u.Port() != "443") {
		return "", errors.New("provide an HTTPS uploader.jp/getuploader.com URL")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host != "uploader.jp" && !strings.HasSuffix(host, ".uploader.jp") && host != "getuploader.com" && !strings.HasSuffix(host, ".getuploader.com") {
		return "", errors.New("unsupported source host")
	}
	return u.String(), nil
}

func safeSourceFilename(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	value = filepath.Base(value)
	value = strings.TrimSpace(strings.Trim(value, "."))
	if value == "" || value == ".." || len(value) > 500 || strings.ContainsRune(value, 0) {
		return ""
	}
	return value
}

// fetchUploaderFileWithLimiter spaces every uploader request, including form
// submissions and redirects, using the calling agent's independent limiter.
func fetchUploaderFileWithLimiter(ctx context.Context, sourceURL string, acceptTerms bool, beforeRequest func(context.Context) error, passwords ...string) (*fetchedUploaderFile, error) {
	password := ""
	if len(passwords) > 0 {
		password = passwords[0]
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar:     jar,
		Timeout: 2 * time.Hour,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return errors.New("too many redirects from uploader.jp")
			}
			if _, err := validateAgentUploaderURL(req.URL.String()); err != nil {
				return errors.New("uploader.jp redirected to an unsupported host; download stopped")
			}
			if beforeRequest != nil {
				if err := beforeRequest(req.Context()); err != nil {
					return err
				}
			}
			return nil
		},
	}
	currentURL := sourceURL
	var referer string
	seenURLs := make(map[string]struct{})
	var artifactDescription, fileDescription string
	var uploadedAt *time.Time
	// The uploader's own description lives on the uploader page ("/<uploader>").
	// A file page repeats it in a second "lead", but its first "lead" is the
	// download instruction, so read the description from the uploader page and
	// keep the file page for the comment only.
	if uploaderpage.IsFilePageURL(currentURL) {
		artifactPage := uploaderpage.ArtifactPageURL(currentURL)
		if description, err := fetchUploaderArtifactDescription(ctx, client, artifactPage, beforeRequest); err == nil {
			artifactDescription = description
		}
	}
fetchLoop:
	for range 4 {
		loopKey := normalizedUploaderLoopKey(currentURL)
		if _, seen := seenURLs[loopKey]; seen {
			return nil, errors.New("ダウンロードページが同じURLを繰り返しました。ページ側の遷移方式が変わった可能性があります。自動取得を停止しました")
		}
		seenURLs[loopKey] = struct{}{}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return nil, errors.New("invalid uploader.jp URL")
		}
		req.Header.Set("User-Agent", "uploader-jp-archive/1.0 (preservation request)")
		req.Header.Set("Accept", "text/html,application/octet-stream,*/*;q=0.8")
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		if beforeRequest != nil {
			if err := beforeRequest(ctx); err != nil {
				return nil, err
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("uploader.jpへの接続に失敗しました: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, fmt.Errorf("uploader.jpがHTTP %dを返しました。時間をおいて再試行してください", resp.StatusCode)
		}
		contentType := strings.ToLower(resp.Header.Get("Content-Type"))
		contentDisposition := resp.Header.Get("Content-Disposition")
		if strings.Contains(strings.ToLower(contentDisposition), "attachment") || (!strings.Contains(contentType, "text/html") && !strings.Contains(contentType, "application/xhtml+xml")) {
			filename := filenameFromContentDisposition(contentDisposition)
			if filename == "" {
				filename = safeSourceFilename(path.Base(resp.Request.URL.Path))
			}
			return &fetchedUploaderFile{
				Body:                resp.Body,
				Filename:            filename,
				MediaType:           contentType,
				ArtifactDescription: artifactDescription,
				FileDescription:     fileDescription,
				UploadedAt:          uploadedAt,
				Size:                resp.ContentLength,
				FinalURL:            resp.Request.URL.String(),
			}, nil
		}

		pageURL := resp.Request.URL
		page, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAgentUploaderHTMLBytes+1))
		resp.Body.Close()
		if readErr != nil || len(page) > maxAgentUploaderHTMLBytes {
			return nil, errors.New("uploader.jpのダウンロードページが大きすぎるか、読み込めませんでした")
		}
		doc, parseErr := xhtml.Parse(bytes.NewReader(page))
		if parseErr != nil {
			return nil, errors.New("uploader.jpのダウンロードページを解析できませんでした")
		}
		pageArtifactDescription, pageFileDescription := extractUploaderDescriptions(doc, uploaderpage.IsFilePageURL(pageURL.String()))
		artifactDescription, fileDescription = mergeUploaderDescriptions(
			artifactDescription,
			fileDescription,
			pageArtifactDescription,
			pageFileDescription,
		)
		if uploadedAt == nil {
			uploadedAt = extractUploaderUploadedAt(doc)
		}
		pageText := strings.ToLower(htmlText(doc))
		hasPassword := hasPasswordInput(doc) || strings.Contains(pageText, "ダウンロードパスワードの認証が必要") || strings.Contains(pageText, "パスワードを入力")
		if hasPassword && password == "" {
			return nil, errors.New("このファイルはダウンロードパスワードが必要です。申請時または管理画面でパスワードを設定してください")
		}
		if hasCaptcha(doc, pageText) {
			return nil, errors.New("このページは画像認証などを要求しています。認証の回避は行いません。管理者がブラウザーで取得してください")
		}
		if !acceptTerms && (strings.Contains(pageText, "利用規約に同意した上で") || strings.Contains(pageText, "同意の上で")) {
			return nil, errors.New("ダウンロード前に利用規約への同意が必要です")
		}

		if nextURL := findMetaRefreshURL(doc, pageURL); nextURL != "" {
			referer = pageURL.String()
			currentURL = nextURL
			continue
		}
		if nextURL := findDirectDownloadLink(doc, pageURL); nextURL != "" {
			referer = pageURL.String()
			currentURL = nextURL
			continue
		}
		// Some uploader templates render the hand-off URL in an onclick/data
		// attribute or inline script instead of a normal anchor. Extract only
		// URLs that still pass the strict uploader-host allowlist below.
		if nextURL := findScriptDownloadURL(page, pageURL); nextURL != "" {
			referer = pageURL.String()
			currentURL = nextURL
			continue
		}
		form, ok := findDownloadForm(doc, pageURL, acceptTerms, password)
		if !ok {
			if hasPassword {
				return nil, errors.New("パスワードフォームを安全に特定できませんでした。フォームの形式が未対応のため自動取得を停止しました")
			}
			return nil, fmt.Errorf("ダウンロード先を自動判定できませんでした（診断: %s）。CAPTCHAやJavaScript認証は自動処理しません", uploaderPageDiagnostic(doc, pageURL, contentType, page))
		}
		// 最初のフォーム（パスワード認証など）を送信する。
		resp, err = submitUploaderForm(
			ctx,
			client,
			form,
			pageURL.String(),
			beforeRequest,
		)
		if err != nil {
			return nil, fmt.Errorf("ダウンロード要求に失敗しました: %w", err)
		}

		// 認証後の確認フォームなど、最初の送信を含めて最大4回までフォームを処理する。
		for formStep := range 4 {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				status := resp.StatusCode
				resp.Body.Close()
				return nil, fmt.Errorf(
					"ダウンロード要求がHTTP %dを返しました",
					status,
				)
			}

			contentType = strings.ToLower(resp.Header.Get("Content-Type"))
			contentDisposition = resp.Header.Get("Content-Disposition")

			// ファイル本体が返された場合。
			if strings.Contains(
				strings.ToLower(contentDisposition),
				"attachment",
			) || (!strings.Contains(contentType, "text/html") &&
				!strings.Contains(contentType, "application/xhtml+xml")) {

				filename := filenameFromContentDisposition(contentDisposition)
				if filename == "" {
					filename = safeSourceFilename(
						path.Base(resp.Request.URL.Path),
					)
				}

				return &fetchedUploaderFile{
					Body:                resp.Body,
					Filename:            filename,
					MediaType:           contentType,
					ArtifactDescription: artifactDescription,
					FileDescription:     fileDescription,
					UploadedAt:          uploadedAt,
					Size:                resp.ContentLength,
					FinalURL:            resp.Request.URL.String(),
				}, nil
			}

			// HTMLレスポンスを読み込む。
			postResponseURL := resp.Request.URL

			page, readErr = io.ReadAll(
				io.LimitReader(resp.Body, maxAgentUploaderHTMLBytes+1),
			)
			resp.Body.Close()

			if readErr != nil || len(page) > maxAgentUploaderHTMLBytes {
				return nil, errors.New(
					"ダウンロード確認ページを読み込めませんでした",
				)
			}

			nextDoc, parseErr := xhtml.Parse(bytes.NewReader(page))
			if parseErr != nil {
				return nil, errors.New(
					"ダウンロード確認ページを解析できませんでした",
				)
			}

			pageArtifactDescription, pageFileDescription := extractUploaderDescriptions(nextDoc, uploaderpage.IsFilePageURL(postResponseURL.String()))
			artifactDescription, fileDescription = mergeUploaderDescriptions(
				artifactDescription,
				fileDescription,
				pageArtifactDescription,
				pageFileDescription,
			)
			if uploadedAt == nil {
				uploadedAt = extractUploaderUploadedAt(nextDoc)
			}

			nextPageText := strings.ToLower(htmlText(nextDoc))

			// パスワード認証が完了していない場合。
			if hasPasswordInput(nextDoc) {
				return nil, errors.New(
					"パスワード認証後も入力画面が表示されました。パスワードが誤っているか、追加操作が必要です",
				)
			}

			// CAPTCHA等は自動処理しない。
			if hasCaptcha(nextDoc, nextPageText) {
				return nil, errors.New(
					"CAPTCHA等の追加認証は自動処理しません",
				)
			}

			// 利用規約への同意が必要な場合。
			if !acceptTerms &&
				(strings.Contains(nextPageText, "利用規約に同意した上で") ||
					strings.Contains(nextPageText, "同意の上で")) {
				return nil, errors.New(
					"ダウンロード前に利用規約への同意が必要です",
				)
			}

			// HTML内の遷移先を確認する。
			nextURL := findMetaRefreshURL(nextDoc, postResponseURL)

			if nextURL == "" {
				nextURL = findDirectDownloadLink(nextDoc, postResponseURL)
			}

			if nextURL == "" {
				nextURL = findScriptDownloadURL(page, postResponseURL)
			}

			if nextURL != "" {
				referer = postResponseURL.String()
				currentURL = nextURL

				// 通常のGET処理に戻る。
				continue fetchLoop
			}

			// 追加フォームがあれば送信する。
			nextForm, ok := findDownloadForm(
				nextDoc,
				postResponseURL,
				acceptTerms,
				password,
			)

			if !ok {
				return nil, fmt.Errorf(
					"追加の確認操作が必要です。管理者がブラウザーで取得してください（診断: %s）",
					uploaderPageDiagnostic(
						nextDoc,
						postResponseURL,
						contentType,
						page,
					),
				)
			}

			if formStep == 3 {
				return nil, errors.New(
					"追加フォームの送信回数が上限を超えました",
				)
			}

			// 次のフォームを送信する。
			resp, err = submitUploaderForm(
				ctx,
				client,
				nextForm,
				postResponseURL.String(),
				beforeRequest,
			)
			if err != nil {
				return nil, fmt.Errorf(
					"追加のダウンロード要求に失敗しました: %w",
					err,
				)
			}
		}
	}
	return nil, errors.New("ダウンロードページの遷移回数が上限を超えました")
}

// fetchUploaderArtifactDescription reads the uploader page and returns the
// uploader's own description (its "lead" element). Failures are non-fatal: the
// fetch falls back to the description repeated on the file page, or to none.
func fetchUploaderArtifactDescription(ctx context.Context, client *http.Client, pageURL string, beforeRequest func(context.Context) error) (string, error) {
	// The shared client waits up to two hours for a download. A description page
	// that never answers must not hold the file fetch that long, so this request
	// gets its own short deadline and failure simply leaves the description empty.
	ctx, cancel := context.WithTimeout(ctx, uploaderArtifactDescriptionTimeout)
	defer cancel()
	if beforeRequest != nil {
		if err := beforeRequest(ctx); err != nil {
			return "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "uploader-jp-archive/1.0 (preservation request)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("uploader page returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAgentUploaderHTMLBytes+1))
	if err != nil || len(body) > maxAgentUploaderHTMLBytes {
		return "", errors.New("uploader page is too large or unreadable")
	}
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	artifactDescription, _ := extractUploaderDescriptions(doc, uploaderpage.IsFilePageURL(resp.Request.URL.String()))
	return artifactDescription, nil
}

func filenameFromContentDisposition(value string) string {
	if value == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	return safeSourceFilename(params["filename"])
}

func htmlText(node *xhtml.Node) string {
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

// Description extraction lives in internal/uploaderpage so the archive API can
// reuse the exact same rules when backfilling records collected before the
// import existed.

func mergeUploaderDescriptions(currentArtifact, currentFile, nextArtifact, nextFile string) (string, string) {
	return uploaderpage.MergeDescriptions(currentArtifact, currentFile, nextArtifact, nextFile)
}

func extractUploaderDescriptions(root *xhtml.Node, filePage bool) (artifactDescription, fileDescription string) {
	return uploaderpage.ExtractDescriptions(root, filePage)
}

// extractUploaderUploadedAt reads the upload date from the "日時" row of the
// download details table. The shared package keeps the JST parsing in one place
// so the archive API can backfill older records the same way.
func extractUploaderUploadedAt(root *xhtml.Node) *time.Time {
	return uploaderpage.ExtractUploadedAt(root)
}

func attr(node *xhtml.Node, key string) string {
	for _, a := range node.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasPasswordInput(root *xhtml.Node) bool {
	found := false
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && n.Data == "input" && strings.EqualFold(attr(n, "type"), "password") {
			found = true
		}
		for child := n.FirstChild; child != nil && !found; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return found
}

func hasCaptcha(root *xhtml.Node, pageText string) bool {
	if strings.Contains(pageText, "recaptcha") || strings.Contains(pageText, "hcaptcha") || strings.Contains(pageText, "captcha") || strings.Contains(pageText, "文字認証") || strings.Contains(pageText, "画像認証") {
		return true
	}
	found := false
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			v := strings.ToLower(attr(n, "name") + " " + attr(n, "id") + " " + attr(n, "class"))
			if strings.Contains(v, "captcha") {
				found = true
			}
		}
		for child := n.FirstChild; child != nil && !found; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return found
}

func findMetaRefreshURL(root *xhtml.Node, base *url.URL) string {
	if root == nil || base == nil {
		return ""
	}
	var found string
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if found != "" {
			return
		}
		if n.Type == xhtml.ElementNode && n.Data == "meta" && strings.EqualFold(strings.TrimSpace(attr(n, "http-equiv")), "refresh") {
			content := attr(n, "content")
			if idx := strings.Index(strings.ToLower(content), "url="); idx >= 0 {
				raw := strings.Trim(strings.TrimSpace(content[idx+4:]), "\\\"'")
				resolved, err := base.Parse(raw)
				if err == nil {
					if isAgentUploaderHandoffURL(resolved) {
						found = resolved.String()
					}
				}
			}
		}
		for child := n.FirstChild; child != nil && found == ""; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return found
}

func uploaderPageDiagnostic(root *xhtml.Node, pageURL *url.URL, contentType string, page []byte) string {
	title := ""
	formSummaries := make([]string, 0, 4)
	anchorCount := 0
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			switch n.Data {
			case "title":
				if title == "" {
					title = strings.Join(strings.Fields(htmlText(n)), " ")
				}
			case "a":
				if strings.TrimSpace(attr(n, "href")) != "" {
					anchorCount++
				}
			case "form":
				if len(formSummaries) < 4 {
					method := strings.ToUpper(strings.TrimSpace(attr(n, "method")))
					if method == "" {
						method = "GET"
					}
					action := attr(n, "action")
					if action == "" {
						action = pageURL.Path
					} else if parsed, err := pageURL.Parse(action); err == nil {
						action = parsed.Path
					} else {
						action = "<invalid>"
					}
					fields := make([]string, 0, 8)
					var fieldWalk func(*xhtml.Node)
					fieldWalk = func(child *xhtml.Node) {
						if child.Type == xhtml.ElementNode && (child.Data == "input" || child.Data == "button" || child.Data == "select" || child.Data == "textarea") {
							name := strings.TrimSpace(attr(child, "name"))
							if name != "" && len(fields) < 8 {
								fields = append(fields, name)
							}
						}
						for c := child.FirstChild; c != nil; c = c.NextSibling {
							fieldWalk(c)
						}
					}
					fieldWalk(n)
					formSummaries = append(formSummaries, fmt.Sprintf("%s %s fields=%s", method, action, strings.Join(fields, ",")))
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	if len(title) > 100 {
		title = title[:100]
	}
	title = strings.ReplaceAll(strings.ReplaceAll(title, "\n", " "), "\r", " ")
	if title == "" {
		title = "(no-title)"
	}
	urlLabel := "unknown"
	if pageURL != nil {
		urlLabel = pageURL.Hostname() + pageURL.EscapedPath()
	}
	scriptHasDownload := strings.Contains(strings.ToLower(string(page)), "download")
	return fmt.Sprintf("url=%s content_type=%q title=%q anchors=%d forms=[%s] script_mentions_download=%t", urlLabel, contentType, title, anchorCount, strings.Join(formSummaries, "; "), scriptHasDownload)
}

func findDirectDownloadLink(root *xhtml.Node, base *url.URL) string {
	if root == nil || base == nil {
		return ""
	}
	best := ""
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if best != "" {
			return
		}
		if n.Type == xhtml.ElementNode && n.Data == "a" {
			href := strings.TrimSpace(attr(n, "href"))
			if href != "" {
				resolved, err := base.Parse(href)
				if err == nil && resolved.String() != base.String() && isAgentUploaderHandoffURL(resolved) {
					best = resolved.String()
					return
				}
			}
		}
		for child := n.FirstChild; child != nil && best == ""; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return best
}

// Only follow actual download hand-off targets. A generic /download/<id> URL
// is another landing page, not a file URL; following it based on an anchor or
// script label caused loops and repeated requests against the same page.
func isAgentUploaderHandoffURL(target *url.URL) bool {
	if target == nil {
		return false
	}
	if _, err := validateAgentUploaderURL(target.String()); err != nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	pathLower := strings.ToLower(target.Path)
	if strings.Contains(pathLower, "downloadx") {
		return true
	}
	directHost := (strings.HasPrefix(host, "dl") || strings.HasPrefix(host, "download")) && strings.HasSuffix(host, ".getuploader.com")
	return directHost && strings.Contains(pathLower, "/g/")
}

func normalizedUploaderLoopKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Fragment = ""
	return u.String()
}

func uploaderFormSubmissionValues(form uploaderForm) url.Values {
	return form.Values
}

var uploaderScriptURLPattern = regexp.MustCompile(`(?i)(?:https?:)?//[a-z0-9.-]*(?:uploader\.jp|getuploader\.com)[^"'\s<>\x60]+|/(?:[a-z0-9_./%+-]*download(?:x|/|\.php)[a-z0-9_./%+-]*)(?:\?[^"'\s<>\x60]*)?`)

func findScriptDownloadURL(page []byte, base *url.URL) string {
	if base == nil {
		return ""
	}
	// JSON/JS sometimes escapes URL slashes as \/.
	searchable := []byte(strings.ReplaceAll(string(page), `\/`, `/`))
	for _, match := range uploaderScriptURLPattern.FindAll(searchable, 64) {
		raw := strings.TrimRight(strings.TrimSpace(string(match)), ");,]}\\")
		resolved, err := base.Parse(raw)
		if err != nil {
			continue
		}
		if _, err := validateAgentUploaderURL(resolved.String()); err != nil {
			continue
		}
		if resolved.String() == base.String() {
			continue
		}
		if isAgentUploaderHandoffURL(resolved) {
			return resolved.String()
		}
	}
	return ""
}

func findDownloadForm(root *xhtml.Node, base *url.URL, acceptTerms bool, passwords ...string) (uploaderForm, bool) {
	password := ""
	if len(passwords) > 0 {
		password = passwords[0]
	}
	var result uploaderForm
	var walk func(*xhtml.Node) bool
	walk = func(n *xhtml.Node) bool {
		if n.Type == xhtml.ElementNode && n.Data == "form" {
			form := uploaderForm{Action: attr(n, "action"), Method: strings.ToUpper(strings.TrimSpace(attr(n, "method"))), Values: url.Values{}}
			if form.Method == "" {
				form.Method = http.MethodGet
			}
			if form.Action == "" {
				form.Action = base.String()
			} else if parsed, err := base.Parse(form.Action); err == nil {
				form.Action = parsed.String()
			}
			var findControls func(*xhtml.Node)
			buttonFound := false
			tokenLikeFound := false
			md5Found := false
			passwordFieldFound := false
			hiddenFieldCount := 0
			findControls = func(node *xhtml.Node) {
				if node.Type == xhtml.ElementNode {
					switch node.Data {
					case "input":
						name, typ, value := attr(node, "name"), strings.ToLower(attr(node, "type")), attr(node, "value")
						if typ == "hidden" && strings.TrimSpace(name) != "" && strings.TrimSpace(value) != "" {
							hiddenFieldCount++
						}
						// Submit inputs often have no name. Their label still identifies the
						// normal download action, so inspect it before checking the name.
						if typ == "submit" || typ == "button" || typ == "image" {
							label := strings.ToLower(
								value + " " +
									name + " " +
									attr(node, "id") + " " +
									attr(node, "alt") + " " +
									attr(node, "title") + " " +
									attr(node, "aria-label"),
							)

							isAction := strings.Contains(label, "ダウンロード") ||
								strings.Contains(label, "download") ||
								strings.Contains(label, "認証")

							if isAction {
								buttonFound = true

								if typ == "submit" && name != "" {
									form.Values.Add(name, value)
								}
							}
						}
						if name != "" {
							nameLower := strings.ToLower(name)
							if strings.Contains(nameLower, "token") && strings.TrimSpace(value) != "" {
								tokenLikeFound = true
							}
							if nameLower == "md5" && strings.TrimSpace(value) != "" {
								md5Found = true
							}
							switch typ {
							case "password":
								passwordFieldFound = true

								if password != "" {
									form.Values.Set(name, password)
									form.PasswordFieldNames = append(
										form.PasswordFieldNames,
										name,
									)
								}
							case "submit", "button", "image", "file":
								// Submit values were handled above; file inputs are never sent.
							case "checkbox", "radio":
								fieldHint := strings.ToLower(name + " " + attr(node, "id") + " " + value)
								termsField := strings.Contains(fieldHint, "agree") || strings.Contains(fieldHint, "kiyaku") || strings.Contains(fieldHint, "terms") || strings.Contains(fieldHint, "rule")
								if attr(node, "checked") != "" || (acceptTerms && termsField) {
									if value == "" {
										value = "on"
									}
									form.Values.Add(name, value)
								}
							default:
								form.Values.Add(name, value)
							}
						}
					case "button":
						label := strings.ToLower(htmlText(node) + " " + attr(node, "name") + " " + attr(node, "id") + " " + attr(node, "title") + " " + attr(node, "aria-label"))
						if strings.Contains(label, "ダウンロード") ||
							strings.Contains(label, "download") ||
							strings.Contains(label, "認証") {
							name := attr(node, "name")
							if name != "" {
								form.Values.Add(name, attr(node, "value"))
							}
							buttonFound = true
						}
					}
				}
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					findControls(child)
				}
			}
			findControls(n)
			// The standard getuploader handshake can be a same-host POST form with a
			// hidden token and an unnamed submit input. Password/CAPTCHA pages are
			// rejected before this helper is called; no authentication is bypassed.
			baseURL, baseErr := url.Parse(base.String())
			formURL, formErr := url.Parse(form.Action)
			sameHost := baseErr == nil && formErr == nil && strings.EqualFold(baseURL.Hostname(), formURL.Hostname())
			formPath := ""
			if formURL != nil {
				formPath = strings.ToLower(formURL.Path)
			}
			downloadAction := strings.Contains(formPath, "/download/") || strings.Contains(formPath, "downloadx")
			// A subset of templates has no readable submit label (or has a JS-bound
			// submit button). Accept a same-host download action with a token, md5, or
			// other hidden fields. Field values are never written to diagnostic logs.
			supportedMethod := form.Method == http.MethodGet || form.Method == http.MethodPost
			sameHostTokenForm := sameHost && downloadAction && tokenLikeFound && supportedMethod
			sameHostMetadataForm := sameHost && downloadAction && md5Found && supportedMethod
			sameHostHiddenForm := sameHost && downloadAction && hiddenFieldCount > 0 && supportedMethod
			sameHostPasswordForm := sameHost && downloadAction && passwordFieldFound && supportedMethod
			if (buttonFound || sameHostTokenForm || sameHostMetadataForm || sameHostHiddenForm || sameHostPasswordForm) && supportedMethod {
				if form.Action != "" {
					result = form
					return true
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if walk(child) {
				return true
			}
		}
		return false
	}
	ok := walk(root)
	return result, ok
}

func submitUploaderForm(
	ctx context.Context,
	client *http.Client,
	form uploaderForm,
	referer string,
	beforeRequest func(context.Context) error,
) (*http.Response, error) {
	formURL, err := validateAgentUploaderURL(form.Action)
	if err != nil {
		return nil, errors.New("フォームの送信先が許可されたドメインではありません")
	}

	method := strings.ToUpper(strings.TrimSpace(form.Method))
	if method == "" {
		method = http.MethodGet
	}

	if method != http.MethodGet && method != http.MethodPost {
		return nil, errors.New("未対応のフォーム送信方式です")
	}

	values := uploaderFormSubmissionValues(form)

	var req *http.Request

	if method == http.MethodPost {
		req, err = http.NewRequestWithContext(
			ctx,
			http.MethodPost,
			formURL,
			strings.NewReader(values.Encode()),
		)
		if err != nil {
			return nil, errors.New("ダウンロード要求を作成できませんでした")
		}

		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		parsed, err := url.Parse(formURL)
		if err != nil {
			return nil, errors.New("フォームの送信先URLが不正です")
		}

		query := parsed.Query()
		for key, fieldValues := range values {
			for _, value := range fieldValues {
				query.Add(key, value)
			}
		}

		parsed.RawQuery = query.Encode()

		req, err = http.NewRequestWithContext(
			ctx,
			http.MethodGet,
			parsed.String(),
			nil,
		)
		if err != nil {
			return nil, errors.New("ダウンロード要求を作成できませんでした")
		}
	}

	req.Header.Set(
		"User-Agent",
		"uploader-jp-archive/1.0 (preservation request)",
	)
	req.Header.Set(
		"Accept",
		"text/html,application/octet-stream,*/*;q=0.8",
	)

	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	if beforeRequest != nil {
		if err := beforeRequest(ctx); err != nil {
			return nil, err
		}
	}

	return client.Do(req)
}
