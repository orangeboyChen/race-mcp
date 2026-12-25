package articles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const listURL = "https://data.wxrank.com/weixin/getps"
const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"

var (
	articlePath    = regexp.MustCompile("^/s(/[a-zA-Z0-9_-]{1,128})?$")
	articleSN      = regexp.MustCompile("^[0-9a-fA-F]{32}$")
	pushBizFormat  = regexp.MustCompile("^[a-zA-Z0-9_+/-]{1,128}={0,2}$")
	textWhitespace = strings.NewReplacer("\n", " ", "\r", " ", "\x00", "")
)

type sources struct {
	token string
	list  *http.Client
	body  *http.Client
}

func newSources(token string) sources {
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:    5 * time.Second,
		IdleConnTimeout:        60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		ForceAttemptHTTP2:      true,
	}
	return sources{
		token: token,
		list: &http.Client{Transport: transport, Timeout: 12 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		body: &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: articleRedirect},
	}
}

type listPage struct {
	Items  []listItem `json:"list"`
	WXID   string     `json:"wxid"`
	Cursor string     `json:"cursor"`
}

type listItem struct {
	Title     string `json:"title"`
	URL       string `json:"art_url"`
	Published string `json:"pub_time"`
	SN        string `json:"sn"`
}

func (s sources) discover(ctx context.Context, account, cursor string) (listPage, error) {
	input := struct {
		Key    string `json:"key"`
		WXID   string `json:"wxid"`
		Cursor string `json:"cursor,omitempty"`
	}{s.token, account, cursor}
	payload, err := json.Marshal(input)
	if err != nil {
		return listPage{}, errors.New("could not encode wxrank request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, listURL, bytes.NewReader(payload))
	if err != nil {
		return listPage{}, errors.New("could not build wxrank request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	body, _, err := readResponse(s.list, req, 1<<20)
	if err != nil {
		return listPage{}, err
	}
	var response struct {
		Code *int      `json:"code"`
		Data *listPage `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Code == nil {
		return listPage{}, errors.New("invalid wxrank response")
	}
	if *response.Code != 0 {
		return listPage{}, fmt.Errorf("wxrank returned code %d", *response.Code)
	}
	if response.Data == nil || response.Data.Items == nil || len(response.Data.Items) > 80 ||
		len(response.Data.Cursor) > 2048 {
		return listPage{}, errors.New("invalid wxrank list data")
	}
	if originalAccountID.MatchString(account) && response.Data.WXID != "" &&
		!strings.EqualFold(response.Data.WXID, account) {
		return listPage{}, errors.New("wxrank returned an unexpected account ID")
	}
	return *response.Data, nil
}

func (item listItem) article(account string) (Article, error) {
	published, err := time.ParseInLocation(time.DateTime, item.Published, shanghai)
	if err != nil {
		return Article{}, errors.New("invalid publication time")
	}
	u, err := weChatURL(item.URL)
	if err != nil {
		return Article{}, err
	}
	title := strings.TrimSpace(item.Title)
	if title == "" || len(title) > 1024 || strings.ContainsRune(title, 0) {
		return Article{}, errors.New("invalid article title")
	}
	q := u.Query()
	sn := item.SN
	if !articleSN.MatchString(sn) {
		sn = oneQueryValue(q, "sn")
	}
	article := Article{Account: account, Title: title, URL: u.String(), PublishedAt: published.UTC()}
	if articleSN.MatchString(sn) {
		article.sourceSN = strings.ToLower(sn)
		article.fallbackID = "wechat:" + article.sourceSN
	}
	if u.Path != "/s" {
		if article.fallbackID == "" {
			article.fallbackID = hashedArticleID(u.Path)
		}
		article.ID = article.fallbackID
		return article, nil
	}
	biz := oneQueryValue(q, "__biz")
	mid, midErr := strconv.ParseUint(oneQueryValue(q, "mid"), 10, 64)
	idx, idxErr := strconv.ParseUint(oneQueryValue(q, "idx"), 10, 8)
	if pushBizFormat.MatchString(biz) && midErr == nil && mid > 0 && idxErr == nil && idx >= 1 && idx <= 8 {
		article.pushBiz, article.pushMID, article.ArticleIndex = biz, strconv.FormatUint(mid, 10), int(idx)
		identity := url.Values{"__biz": {biz}, "mid": {article.pushMID}, "idx": {strconv.FormatUint(idx, 10)}}.Encode()
		article.ID = hashedArticleID("/s?" + identity)
		return article, nil
	}
	if article.fallbackID != "" {
		article.ID = article.fallbackID
		return article, nil
	}
	return Article{}, errors.New("article URL has no stable identity")
}

func oneQueryValue(values url.Values, key string) string {
	if len(values[key]) == 1 {
		return values.Get(key)
	}
	return ""
}

func hashedArticleID(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return "wechat:" + hex.EncodeToString(sum[:])
}

func weChatURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || u.User != nil || u.Host != "mp.weixin.qq.com" ||
		(u.Scheme != "https" && u.Scheme != "http") || !articlePath.MatchString(u.EscapedPath()) {
		return nil, errors.New("expected a public WeChat article URL")
	}
	// Some list entries carry HTML-escaped query separators. Normalize both
	// newly discovered links and previously persisted links before fetching.
	u.RawQuery = strings.ReplaceAll(u.RawQuery, "&amp;", "&")
	return u, nil
}

func articleRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 2 || req.URL.Scheme != "https" {
		return http.ErrUseLastResponse
	}
	if _, err := weChatURL(req.URL.String()); err != nil {
		return http.ErrUseLastResponse
	}
	req.Header.Del("Referer")
	return nil
}

func (s sources) fetchBody(ctx context.Context, raw string) (articlePage, error) {
	u, err := weChatURL(raw)
	if err != nil {
		return articlePage{}, err
	}
	u.Scheme, u.Fragment = "https", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return articlePage{}, errors.New("could not build article request")
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	body, contentType, err := readResponse(s.body, req, 8<<20)
	if err != nil {
		return articlePage{}, err
	}
	if contentType != "" {
		media, _, _ := mime.ParseMediaType(contentType)
		if media != "text/html" && media != "application/xhtml+xml" {
			return articlePage{}, errors.New("unexpected article content type")
		}
	}
	return parseArticle(bytes.NewReader(body), u)
}

func readResponse(client *http.Client, req *http.Request, maxBytes int64) ([]byte, string, error) {
	res, err := client.Do(req)
	if err != nil {
		// Transport errors can contain sensitive request data.
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return nil, "", errors.New("upstream request timed out")
		case errors.Is(err, errCallbackDNS):
			return nil, "", errors.New("upstream DNS lookup failed")
		case errors.Is(err, errCallbackAddress):
			return nil, "", errors.New("upstream address rejected by public-network policy")
		default:
			return nil, "", errors.New("upstream transport failed")
		}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("upstream HTTP status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, "", errors.New("could not read upstream response")
	}
	if int64(len(body)) > maxBytes {
		return nil, "", errors.New("upstream response exceeded size limit")
	}
	return body, res.Header.Get("Content-Type"), nil
}

type articlePage struct {
	title, author, publisher, body string
	images                         []ArticleImage
}

func parseArticle(r io.Reader, base *url.URL) (articlePage, error) {
	root, err := html.Parse(r)
	if err != nil {
		return articlePage{}, errors.New("invalid article HTML")
	}
	var doc articlePage
	var ogTitle, metaAuthor string
	var walk func(*html.Node, bool)
	walk = func(n *html.Node, inHeader bool) {
		if n.Type == html.ElementNode {
			if ignoredElement(n.Data) {
				return
			}
			switch attr(n, "id") {
			case "js_content":
				seen := make(map[string]bool)
				doc.body = renderText(n, func(image *html.Node) {
					if len(doc.images) >= maxArticleImages {
						return
					}
					ref, identity := imageReference(image, n, base)
					if identity != "" && !seen[identity] {
						seen[identity] = true
						ref.Index = len(doc.images) + 1
						doc.images = append(doc.images, ref)
					}
				})
				return
			case "activity-name":
				doc.title = plainText(n)
			case "meta_content":
				inHeader = true
			case "js_name":
				doc.publisher = plainText(n)
			case "js_author_name":
				doc.author = plainText(n)
			}
			if n.Data == "meta" && n.Parent != nil && n.Parent.Data == "head" {
				switch {
				case attr(n, "property") == "og:title":
					ogTitle = strings.TrimSpace(attr(n, "content"))
				case attr(n, "name") == "author":
					metaAuthor = strings.TrimSpace(attr(n, "content"))
				}
			}
			if inHeader && doc.author == "" && n.Data == "span" &&
				attr(n, "class") == "rich_media_meta rich_media_meta_text" && attr(n, "id") == "" {
				doc.author = plainText(n)
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child, inHeader)
		}
	}
	walk(root, false)
	if endMarkerOnly(doc.body) {
		doc.body = ""
	}
	if doc.body == "" && len(doc.images) == 0 {
		return articlePage{}, errors.New("article body missing, blocked or unsupported")
	}
	if len(doc.body) > 128<<10 {
		return articlePage{}, errors.New("article text exceeded size limit")
	}
	doc.title = metadataText(doc.title, ogTitle)
	doc.author = metadataText(doc.author, metaAuthor)
	doc.publisher = metadataText(doc.publisher, "")
	return doc, nil
}

func metadataText(value, fallback string) string {
	if value == "" {
		value = fallback
	}
	if len(value) > 1024 || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return ""
	}
	return value
}

func ignoredElement(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "template", "svg", "iframe":
		return true
	default:
		return false
	}
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func endMarkerOnly(text string) bool {
	text = strings.ToLower(strings.Trim(text, " \n\r\t-.—–_·•*~。!！"))
	switch text {
	case "the end", "end", "完", "全文完", "本文完":
		return true
	default:
		return false
	}
}

func plainText(n *html.Node) string { return renderText(n, nil) }

func renderText(n *html.Node, onImage func(*html.Node)) string {
	var out strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			// Whitespace in HTML source folds within a paragraph.
			out.WriteString(textWhitespace.Replace(node.Data))
			return
		}
		if node.Type == html.ElementNode && ((node.Namespace == "" && node.Data == "img") ||
			(node.Namespace == "svg" && node.Data == "image")) {
			if onImage != nil {
				onImage(node)
			}
			return
		}
		if node.Namespace == "svg" {
			switch node.Data {
			case "svg", "g", "a", "switch":
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					if child.Type == html.ElementNode && child.Namespace == "svg" {
						walk(child)
					}
				}
				return
			case "foreignObject":
				// WeChat designs can place visible HTML headings inside SVG.
				out.WriteByte('\n')
				defer out.WriteByte('\n')
			default:
				return
			}
		} else if ignoredElement(node.Data) {
			return
		}
		if node.Data == "br" {
			out.WriteByte('\n')
			return
		}
		switch node.Data {
		case "p", "div", "section", "li", "tr", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6":
			out.WriteByte('\n')
			defer out.WriteByte('\n')
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	var lines []string
	for _, line := range strings.Split(out.String(), "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
