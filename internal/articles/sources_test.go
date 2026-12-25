package articles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fixtureResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {contentType}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func fixtureHTML(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("testdata/public_article.html")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestDiscoveryContract(t *testing.T) {
	source := newSources("synthetic-key")
	for _, tc := range []struct {
		name, cursor, response, wantError string
	}{
		{"first page", "", `{"code":0,"data":{"list":[{"pub_time":"2027-01-02 11:22:33","title":"Fixture race","sn":"0123456789abcdef0123456789abcdef","art_url":"http://mp.weixin.qq.com/s/Synthetic","pic_url":"https://example.invalid/image"}],"wxid":"gh_fixture","cursor":"page-2"}}`, ""},
		{"next page", "page-2", `{"code":0,"data":{"list":[],"wxid":"gh_fixture","cursor":""}}`, ""},
		{"insufficient quota", "", `{"code":1000,"msg":"secret data"}`, "wxrank returned code 1000"},
		{"missing code", "", `{"data":{"list":[]}}`, "invalid wxrank response"},
		{"wrong account", "", `{"code":0,"data":{"list":[],"wxid":"gh_other"}}`, "unexpected account ID"},
		{"missing list", "", `{"code":0,"data":{"cursor":"page-2"}}`, "invalid wxrank list data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source.list.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != listURL || r.Header.Get("Content-Type") != "application/json" {
					t.Fatalf("unexpected discovery request %s %s", r.Method, r.URL)
				}
				var args map[string]string
				if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
					t.Fatal(err)
				}
				if args["key"] != "synthetic-key" || args["wxid"] != "gh_fixture" || args["cursor"] != tc.cursor {
					t.Fatal("wrong wxrank arguments")
				}
				if _, present := args["cursor"]; present != (tc.cursor != "") {
					t.Fatal("first page must omit cursor")
				}
				return fixtureResponse(200, "application/json", tc.response), nil
			})
			page, err := source.discover(t.Context(), "gh_fixture", tc.cursor)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "secret data") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "first page" {
				a, err := page.Items[0].article("gh_fixture")
				if err != nil || page.Cursor != "page-2" || a.PublishedAt.Format(time.RFC3339) != "2027-01-02T03:22:33Z" ||
					a.URL != "http://mp.weixin.qq.com/s/Synthetic" || a.ID != "wechat:0123456789abcdef0123456789abcdef" {
					t.Fatalf("unexpected page %+v article %+v: %v", page, a, err)
				}
			}
		})
	}
}

func TestFetchPublicArticle(t *testing.T) {
	source := newSources("synthetic-key")
	body := fixtureHTML(t)
	calls := 0
	source.body.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.Host != "mp.weixin.qq.com" || r.URL.Scheme != "https" ||
			r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("User-Agent") != browserUA ||
			r.Header.Get("Referer") != "" || strings.Contains(r.URL.String(), "synthetic-key") {
			t.Fatal("article request must be anonymous ordinary HTTPS")
		}
		if r.URL.Path == "/s/ShortFixture" {
			response := fixtureResponse(http.StatusFound, "", "")
			response.Header.Set("Location", "/s/FullFixture")
			return response, nil
		}
		return fixtureResponse(200, "text/html; charset=utf-8", body), nil
	})
	got, err := source.fetchBody(t.Context(), "http://mp.weixin.qq.com/s/ShortFixture#rd")
	want := articlePage{title: "Synthetic spring race", author: "Fixture Writer", publisher: "Fixture Running Club", body: "第一段。 Start here & continue.\nSecond paragraph.\nNext line."}
	if err != nil || !reflect.DeepEqual(got, want) || calls != 2 {
		t.Fatalf("body %+v; calls %d; error %v", got, calls, err)
	}
}

func TestWeChatFetchFailures(t *testing.T) {
	for _, tc := range []struct {
		name, requestURL, location, mime, body, want string
	}{
		{"invalid host", "https://mp.weixin.qq.com.example.invalid/s/Fake", "", "", "", "public WeChat article URL"},
		{"embedded user", "https://user@mp.weixin.qq.com/s/Fake", "", "", "", "public WeChat article URL"},
		{"redirect to validation", "", "/mp/wappoc_appmsgcaptcha", "", "", "HTTP status 302"},
		{"redirect off host", "", "https://example.invalid/s/Fixture", "", "", "HTTP status 302"},
		{"redirect cleartext", "", "http://mp.weixin.qq.com/s/Fixture", "", "", "HTTP status 302"},
		{"redirect chain", "", "/s/Fixture", "", "", "HTTP status 302"},
		{"validation response", "", "", "text/html", "<html><p>Validation required</p></html>", "missing, blocked or unsupported"},
		{"empty body", "", "", "text/html", "<div id=js_content><img src=x></div>", "missing, blocked or unsupported"},
		{"JSON response", "", "", "application/json", "{}", "unexpected article content type"},
		{"oversize response", "", "", "text/html", strings.Repeat("a", (8<<20)+1), "response exceeded size limit"},
		{"oversize text", "", "", "text/html", "<div id=js_content>" + strings.Repeat("a", (128<<10)+1) + "</div>", "text exceeded size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newSources("fixture")
			calls := 0
			source.body.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "mp.weixin.qq.com" || r.URL.Path != "/s/Fixture" || r.URL.Scheme != "https" {
					t.Fatal("unsafe redirect reached transport")
				}
				if tc.location != "" {
					response := fixtureResponse(http.StatusFound, "", "")
					response.Header.Set("Location", tc.location)
					return response, nil
				}
				return fixtureResponse(200, tc.mime, tc.body), nil
			})
			raw := tc.requestURL
			if raw == "" {
				raw = "https://mp.weixin.qq.com/s/Fixture"
			}
			_, err := source.fetchBody(t.Context(), raw)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %s", err, tc.want)
			}
			if tc.requestURL != "" && calls != 0 {
				t.Fatalf("invalid request reached transport %d times", calls)
			}
		})
	}
}

func TestSourceErrorsExcludeCredentials(t *testing.T) {
	source := newSources("fixture-secret")
	source.list.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("invalid upstream fixture-secret")
	})
	if _, err := source.discover(t.Context(), "gh_fixture", ""); err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("unexpected error %v", err)
	}
	source.list.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		res := fixtureResponse(302, "", "")
		res.Header.Set("Location", "https://example.invalid")
		return res, nil
	})
	if _, err := source.discover(t.Context(), "gh_fixture", ""); fmt.Sprint(err) != "upstream HTTP status 302" {
		t.Fatalf("list redirects must fail: %v", err)
	}
}

func TestArticleFallbackIdentity(t *testing.T) {
	item := listItem{Title: "Fixture", Published: "2027-01-02 11:22:33", URL: "http://mp.weixin.qq.com/s?__biz=fixture&mid=42&idx=2&scene=one#rd"}
	first, err := item.article("gh_fixture")
	if err != nil {
		t.Fatal(err)
	}
	item.URL = "https://mp.weixin.qq.com/s?idx=2&mid=42&__biz=fixture&scene=two"
	second, err := item.article("gh_fixture")
	if err != nil || first.ID != second.ID {
		t.Fatalf("%+v %+v %v", first, second, err)
	}
	for _, invalid := range []listItem{
		{Title: "fixture", Published: "01/02/2027", URL: item.URL},
		{Title: "fixture", Published: item.Published, URL: "https://mp.weixin.qq.com:8443/s/fixture"},
		{Title: "fixture", Published: item.Published, URL: "https://mp.weixin.qq.com/s"},
		{Published: item.Published, URL: item.URL},
	} {
		if _, err := invalid.article("gh_fixture"); err == nil {
			t.Fatalf("accepted malformed item %+v", invalid)
		}
	}
}

func TestMetadataFallbackKeepsAuthorSeparate(t *testing.T) {
	doc, err := parseArticle(strings.NewReader(`<head>
		<meta property="og:title" content="Fixture title">
		<meta name="author" content="Fixture writer"></head>
		<body><a id="js_name">Fixture publisher</a>
		<div id="meta_content"><span id="publish_time" class="rich_media_meta rich_media_meta_text">00:00</span></div>
		<div id="js_content"><p>Fixture body</p><span id="js_author_name">Body text</span></div></body>`), nil)
	want := articlePage{title: "Fixture title", author: "Fixture writer", publisher: "Fixture publisher", body: "Fixture body\nBody text"}
	if err != nil || !reflect.DeepEqual(doc, want) {
		t.Fatalf("unexpected article metadata: %+v %v", doc, err)
	}
}

func TestReadResponseTimeoutAndPartialBody(t *testing.T) {
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, listURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: fixtureTransport(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})}
	if _, _, err := readResponse(client, request, 1024); fmt.Sprint(err) != "upstream request timed out" {
		t.Fatalf("unexpected timeout %v", err)
	}
	client.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
		response := fixtureResponse(200, "text/html", "")
		response.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		return response, nil
	})
	if _, _, err := readResponse(client, request, 1024); fmt.Sprint(err) != "could not read upstream response" {
		t.Fatalf("unexpected read failure %v", err)
	}
}

func TestParseArticlePreservesTextFromSVGForeignObject(t *testing.T) {
	doc, err := parseArticle(strings.NewReader(`<div id="js_content">
		<p>First paragraph</p>
		<svg viewBox="0 0 100 20">
		  <title>Graphic title</title>
		  <defs><foreignObject><p>Definition text</p></foreignObject></defs>
		  <g><foreignObject><section><p>Visible <strong>heading</strong></p>
		    <script>ignore()</script><style>style data</style>
		  </section></foreignObject></g>
		</svg>
		<section>Second paragraph</section>
	</div>`), nil)
	if err != nil || doc.body != "First paragraph\nVisible heading\nSecond paragraph" {
		t.Fatalf("unexpected article body %q: %v", doc.body, err)
	}
}
