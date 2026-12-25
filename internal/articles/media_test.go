package articles

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

const (
	fixtureImage         = "https://mmbiz.qpic.cn/sz_mmbiz_png/FirstFixture/640?wx_fmt=png&from=appmsg"
	secondImage          = "https://mmbiz.qpic.cn/mmbiz_jpg/SecondFixture/0"
	thirdImage           = "https://mmbiz.qpic.cn/mmbiz_png/ThirdFixture/640"
	fixtureHTMLImageOnly = `<h1 id="activity-name">Fixture notice</h1>
		<div id="js_content"><img class="rich_pages wxw-img" data-w="1080" data-ratio="2.6"
		data-src="//mmbiz.qpic.cn/sz_mmbiz_png/FirstFixture/640?wx_fmt=png&amp;from=appmsg"><p>- THE END -</p></div>`
)

func TestArticleExtractsOrderedPublicMedia(t *testing.T) {
	base, _ := url.Parse("https://mp.weixin.qq.com/s/Fixture")
	doc, err := parseArticle(strings.NewReader(`
		<img src="https://mmbiz.qpic.cn/mmbiz_png/OutsideBody/0">
		<div id="js_content">
		 <p>Fixture heading</p>
		 <img data-src="//mmbiz.qpic.cn/sz_mmbiz_png/FirstFixture/640?wx_fmt=png&amp;from=appmsg"
		    src="data:image/gif;base64,stub" alt="Race map">
		 <img src="https://mmbiz.qlogo.cn/mmbiz_png/FirstFixture/0?wx_fmt=png">
		 <img class="wx_img_emoji" src="https://mmbiz.qpic.cn/mmbiz_png/DecorativeEmoji/0">
		 <img data-w="1" src="https://mmbiz.qpic.cn/mmbiz_png/Tracker/0">
		 <img style="display: none !important" src="https://mmbiz.qpic.cn/mmbiz_png/Hidden/0">
		 <span hidden><img src="https://mmbiz.qpic.cn/mmbiz_png/HiddenParent/0"></span>
		 <img src="https://mmbiz.qpic.cn/mmopen/Avatar/64">
		 <img src="/mp/res/logo">
		 <img data-src="https://outside.invalid/mmbiz_jpg/Bad/0" data-original="http://mmbiz.qpic.cn/mmbiz_jpg/SecondFixture/0#anchor">
		 <svg>
		   <defs><image href="https://mmbiz.qpic.cn/mmbiz_png/SVGDefinition/640"></image></defs>
		   <g><image href="https://mmbiz.qpic.cn/mmbiz_png/ThirdFixture/640"></image></g>
		   <foreignObject><p>Fixture SVG caption</p><img data-lazy-src="https://mmbiz.qpic.cn/mmbiz_png/FourthFixture/640"></foreignObject>
		 </svg>
		 <p>Fixture closing text</p>
		</div>`), base)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{fixtureImage, secondImage, thirdImage, "https://mmbiz.qpic.cn/mmbiz_png/FourthFixture/640"}
	if len(doc.images) != len(want) || doc.body != "Fixture heading\nFixture SVG caption\nFixture closing text" {
		t.Fatalf("unexpected body or image count: %+v", doc)
	}
	for i, image := range doc.images {
		if image.Index != i+1 || image.URL != want[i] {
			t.Fatalf("wrong ordered reference %+v", image)
		}
	}
	if doc.images[0].Alt != "Race map" {
		t.Fatalf("wrong alt text: %q", doc.images[0].Alt)
	}
}

func TestImageOnlyArticleAndPlaceholderText(t *testing.T) {
	doc, err := parseArticle(strings.NewReader(fixtureHTMLImageOnly), nil)
	if err != nil || doc.body != "" || len(doc.images) != 1 || doc.images[0].URL != fixtureImage {
		t.Fatalf("image-only notice: %+v %v", doc, err)
	}
	doc, err = parseArticle(strings.NewReader(strings.ReplaceAll(fixtureHTMLImageOnly, "<p>- THE END -</p>", "")), nil)
	if err != nil || doc.body != "" || len(doc.images) != 1 {
		t.Fatalf("notice without any text: %+v %v", doc, err)
	}
	_, err = parseArticle(strings.NewReader(`<div id="js_content"><img src="https://example.invalid/logo.png"><p>- THE END -</p></div>`), nil)
	if err == nil {
		t.Fatal("an ending marker and unapproved image are not article content")
	}
	var markup strings.Builder
	markup.WriteString(`<div id="js_content">`)
	for i := range maxArticleImages + 5 {
		markup.WriteString(`<img src="https://mmbiz.qpic.cn/mmbiz_png/Image` + strconv.Itoa(i) + `/640">`)
	}
	markup.WriteString("</div>")
	capped, err := parseArticle(strings.NewReader(markup.String()), nil)
	if err != nil || len(capped.images) != maxArticleImages || capped.images[maxArticleImages-1].Index != maxArticleImages {
		t.Fatalf("image limit was not applied: %d %v", len(capped.images), err)
	}
}

func TestStoredArticleLinkNormalizesEscapedQuery(t *testing.T) {
	source := newSources("fixture")
	raw := "http://mp.weixin.qq.com/s?__biz=Fixture%3D%3D&amp;mid=42&amp;idx=3&amp;scene=126"
	item := listItem{URL: raw, Title: "Fixture", Published: "2026-12-25 13:24:02"}
	got, err := item.article("gh_fixture")
	if err != nil || got.ArticleIndex != 3 || strings.Contains(got.URL, "&amp;") {
		t.Fatalf("invalid normalized entry: %+v %v", got, err)
	}
	source.body.Transport = fixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Query().Get("idx") != "3" || req.URL.Query().Get("mid") != "42" {
			t.Fatalf("legacy stored URL was not normalized: %s", req.URL)
		}
		return fixtureResponse(200, "text/html", fixtureHTMLImageOnly), nil
	})
	if doc, err := source.fetchBody(t.Context(), raw); err != nil || len(doc.images) != 1 {
		t.Fatalf("could not recover stored article with escaped separators: %+v %v", doc, err)
	}
}

func TestPublicArticleImageLinkPolicy(t *testing.T) {
	base, err := url.Parse("https://mp.weixin.qq.com/s/Fixture")
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"",
		" https://mmbiz.qpic.cn/mmbiz_png/Fixture/640",
		"data:image/png;base64,stub",
		"file:///mmbiz_png/Fixture/640",
		"https://user@mmbiz.qpic.cn/mmbiz_png/Fixture/640",
		"https://mmbiz.qpic.cn:8443/mmbiz_png/Fixture/640",
		"https://mmbiz.qpic.cn.example.invalid/mmbiz_png/Fixture/640",
		"https://mmbiz.qpic.cn/mmopen/Avatar/64",
		"https://mmbiz.qpic.cn/mmbiz_png/../640",
		"https://mmbiz.qpic.cn/mmbiz_png/%2e%2e/640",
		"https://mmbiz.qpic.cn/mmbiz_png/" + strings.Repeat("A", 2048) + "/640",
		"/mmbiz_png/OffCDN/640",
	} {
		if link, identity := mediaURL(raw, base); link != nil || identity != "" {
			t.Errorf("unexpected media link for %q", raw)
		}
	}
	link, identity := mediaURL("http://mmbiz.qlogo.cn/mmbiz_png/Fixture/640?wx_fmt=png#fragment", base)
	if link == nil || link.String() != "https://mmbiz.qlogo.cn/mmbiz_png/Fixture/640?wx_fmt=png" || identity != "Fixture" {
		t.Fatalf("public link not normalized: %v %q", link, identity)
	}
}
