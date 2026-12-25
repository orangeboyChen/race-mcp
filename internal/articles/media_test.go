package articles

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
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

func TestImageFetchBoundsAndRedirectPolicy(t *testing.T) {
	pngBytes := testPNG(t)
	dimensions := bytes.Clone(pngBytes)
	binary.BigEndian.PutUint32(dimensions[16:20], 8000)
	binary.BigEndian.PutUint32(dimensions[20:24], 8000)
	binary.BigEndian.PutUint32(dimensions[29:33], crc32.ChecksumIEEE(dimensions[12:29]))

	for _, tc := range []struct {
		name, raw, location, content, data, wantError string
		status                                        int
		wantCalls                                     int
	}{
		{name: "image", status: 200, content: "image/png", data: string(pngBytes), wantCalls: 1},
		{name: "generic content type", status: 200, content: "application/octet-stream", data: string(pngBytes), wantCalls: 1},
		{name: "same media redirect", location: thirdImage + "?from=appmsg", status: 200, content: "image/png", data: string(pngBytes), wantCalls: 2},
		{name: "other stored image redirect", location: secondImage, wantError: "status 302", wantCalls: 1},
		{name: "off-site redirect", location: "https://example.invalid/asset", wantError: "status 302", wantCalls: 1},
		{name: "cleartext redirect", location: strings.Replace(thirdImage, "https:", "http:", 1), wantError: "status 302", wantCalls: 1},
		{name: "invalid host", raw: "https://mmbiz.qpic.cn.example.invalid/mmbiz_png/Pretender/640", wantError: "policy"},
		{name: "IP URL", raw: "https://127.0.0.1/mmbiz_png/Pretender/640", wantError: "policy"},
		{name: "credentials", raw: "https://user@mmbiz.qpic.cn/mmbiz_png/Pretender/640", wantError: "policy"},
		{name: "port", raw: "https://mmbiz.qpic.cn:8443/mmbiz_png/Pretender/640", wantError: "policy"},
		{name: "status error", status: 404, content: "text/html", data: "Gone", wantError: "status 404", wantCalls: 1},
		{name: "HTML", status: 200, content: "text/html", data: "<p>blocked</p>", wantError: "format or dimensions", wantCalls: 1},
		{name: "mismatched media", status: 200, content: "text/html", data: string(pngBytes), wantError: "content type", wantCalls: 1},
		{name: "excess dimensions", status: 200, content: "image/png", data: string(dimensions), wantError: "dimensions", wantCalls: 1},
		{name: "excess bytes", status: 200, content: "image/png", data: strings.Repeat("x", maxImageBytes+1), wantError: "size limit", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMediaClient()
			calls := 0
			client.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" ||
					r.Header.Get("Referer") != "" || r.URL.Host != "mmbiz.qpic.cn" {
					t.Fatalf("unexpected outgoing image request %s %s", r.Method, r.URL)
				}
				if tc.location != "" && calls == 1 {
					res := fixtureResponse(302, "", "")
					res.Header.Set("Location", tc.location)
					return res, nil
				}
				return fixtureResponse(tc.status, tc.content, tc.data), nil
			})
			raw := tc.raw
			if raw == "" {
				raw = thirdImage
			}
			body, media, err := fetchArticleImage(t.Context(), client, raw)
			if tc.wantError == "" {
				if err != nil || media != "image/png" || !bytes.Equal(body, pngBytes) {
					t.Fatalf("invalid native image result %s: %v", media, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("want %q, got %v", tc.wantError, err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("made %d requests, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}
