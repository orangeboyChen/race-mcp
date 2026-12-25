package articles

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

const maxArticleImages = 40

type ArticleImage struct {
	Index int    `json:"index"`
	URL   string `json:"url"`
	Alt   string `json:"alt,omitempty"`
}

// WeChat's public article media uses these CDN paths. Other paths on
// the CDN (such as avatars) and arbitrary links in article HTML are not media.
var articleMediaPath = regexp.MustCompile(`^/(?:sz_)?mmbiz(?:_[a-z0-9]+)?/([a-zA-Z0-9_=-]{1,512})/[0-9]{1,5}$`)

func mediaURL(raw string, base *url.URL) (*url.URL, string) {
	if raw == "" || len(raw) > 2048 {
		return nil, ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return nil, ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	} else if u.Host != "" && u.Scheme == "" {
		u.Scheme = "https"
	}
	if (u.Scheme != "http" && u.Scheme != "https") ||
		(u.Host != "mmbiz.qpic.cn" && u.Host != "mmbiz.qlogo.cn") {
		return nil, ""
	}
	match := articleMediaPath.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return nil, ""
	}
	u.Scheme, u.Fragment, u.RawFragment = "https", "", ""
	return u, match[1]
}

func visibleMedia(node, root *html.Node) bool {
	for n := node; n != nil && n != root; n = n.Parent {
		for _, a := range n.Attr {
			if a.Key == "hidden" || (a.Key == "aria-hidden" && strings.EqualFold(a.Val, "true")) {
				return false
			}
		}
		for _, class := range strings.Fields(strings.ToLower(attr(n, "class"))) {
			switch class {
			case "emoji", "wx_img_emoji", "weui-emoji", "qr_code", "qr_code_pc_img", "js_qrcode_img",
				"avatar", "jump_author_avatar", "tracking", "tracking-pixel", "spacer", "placeholder":
				return false
			}
		}
		for part := range strings.SplitSeq(strings.ToLower(attr(n, "style")), ";") {
			key, value, _ := strings.Cut(part, ":")
			value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "!important"))
			switch strings.TrimSpace(key) {
			case "display":
				if value == "none" {
					return false
				}
			case "visibility":
				if value == "hidden" {
					return false
				}
			case "width", "height":
				if tinyImageDimension(value) {
					return false
				}
			}
		}
	}
	for _, key := range []string{"width", "height", "data-w", "data-h"} {
		if tinyImageDimension(attr(node, key)) {
			return false
		}
	}
	return true
}

func tinyImageDimension(raw string) bool {
	n, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(raw, "px")), 64)
	return err == nil && n >= 0 && n <= 12
}

func imageReference(node, root *html.Node, base *url.URL) (ArticleImage, string) {
	if !visibleMedia(node, root) {
		return ArticleImage{}, ""
	}
	for _, key := range []string{"data-src", "data-original", "data-lazy-src", "src", "href"} {
		u, identity := mediaURL(strings.TrimSpace(attr(node, key)), base)
		if u != nil {
			return ArticleImage{URL: u.String(), Alt: metadataText(strings.Join(strings.Fields(attr(node, "alt")), " "), "")}, identity
		}
	}
	return ArticleImage{}, ""
}
