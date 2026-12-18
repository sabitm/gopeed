package http

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GopeedLab/gopeed/pkg/base"
	fhttp "github.com/GopeedLab/gopeed/pkg/protocol/http"
)

func browserMediaTestTransport(t *testing.T, servers ...*httptest.Server) *http.Transport {
	t.Helper()
	pool := x509.NewCertPool()
	for _, server := range servers {
		cert := server.Certificate()
		if cert == nil {
			t.Fatal("server is not using TLS")
		}
		pool.AddCert(cert)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}
	t.Cleanup(transport.CloseIdleConnections)
	return transport
}

func browserMediaTestClient(t *testing.T, f *Fetcher, servers ...*httptest.Server) *http.Client {
	t.Helper()
	client := f.buildClient()
	client.Transport = browserMediaTestTransport(t, servers...)
	return client
}

func TestBrowserMediaCredentialsWireContract(t *testing.T) {
	var extra fhttp.ReqExtra
	raw := []byte(`{"method":"GET","header":{"Referer":"https://page.example"},"browserMediaCredentials":{"url":"https://media.example/file.mp4?asset=1","cookie":"sid=test","authorization":"Bearer test"}}`)
	if err := json.Unmarshal(raw, &extra); err != nil {
		t.Fatal(err)
	}
	creds := extra.BrowserMediaCredentials
	if creds == nil || creds.URL != "https://media.example/file.mp4?asset=1" || creds.Cookie != "sid=test" || creds.Authorization != "Bearer test" {
		t.Fatalf("unexpected decoded credentials: %+v", creds)
	}
	encoded, err := json.Marshal(&fhttp.ReqExtra{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "browserMediaCredentials") {
		t.Fatalf("optional credentials were not omitted: %s", encoded)
	}
}

func TestBrowserMediaCredentialsDirectTLSGET(t *testing.T) {
	type seenRequest struct {
		method   string
		path     string
		rawQuery string
		header   http.Header
	}
	seen := make(chan seenRequest, 1)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- seenRequest{method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery, header: r.Header.Clone()}
		w.Header().Set(base.HttpHeaderContentLength, "5")
		_, _ = w.Write([]byte("video"))
	}))
	defer origin.Close()

	rawURL := origin.URL + "/file.mp4?asset=1&sig=a%2Fb"
	task := &base.Request{URL: rawURL, Extra: &fhttp.ReqExtra{BrowserMediaCredentials: &fhttp.BrowserMediaCredentials{
		URL: rawURL, Cookie: "sid=test", Authorization: "Bearer test",
	}}}
	f := buildFetcher()
	f.meta.Req = task
	req, err := f.buildRequest(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != rawURL || req.Context().Value(browserMediaScopeKey{}) == nil {
		t.Fatal("scoped request was not marked with the exact URL")
	}
	resp, err := browserMediaTestClient(t, f, origin).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "video" {
		t.Fatalf("direct download failed: status=%d body=%q err=%v", resp.StatusCode, body, err)
	}
	got := <-seen
	if got.method != http.MethodGet || got.path != "/file.mp4" || got.rawQuery != "asset=1&sig=a%2Fb" {
		t.Fatalf("unexpected request: method=%s path=%s query=%s", got.method, got.path, got.rawQuery)
	}
	if got.header.Get("Cookie") != "sid=test" || got.header.Get("Authorization") != "Bearer test" {
		t.Fatalf("media request did not receive the scoped credentials: %v", got.header)
	}
}

func TestBrowserMediaCredentialsStaySeparateFromOrdinaryHeaders(t *testing.T) {
	headers := make(chan http.Header, 3)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	rawURL := origin.URL + "/file.mp4?asset=1"
	tests := []struct {
		name    string
		creds   *fhttp.BrowserMediaCredentials
		header  map[string]string
		cookie  string
		auth    string
		hasAuth bool
	}{
		{
			name:   "scoped cookie replaces ordinary credentials",
			creds:  &fhttp.BrowserMediaCredentials{URL: rawURL, Cookie: "sid=scoped"},
			header: map[string]string{"Cookie": "ordinary=1", "Authorization": "Bearer ordinary", "X-Keep": "yes"},
			cookie: "sid=scoped",
		},
		{
			name:    "both scoped headers replace ordinary credentials",
			creds:   &fhttp.BrowserMediaCredentials{URL: rawURL, Cookie: "sid=scoped", Authorization: "Bearer scoped"},
			header:  map[string]string{"Cookie": "ordinary=1", "Authorization": "Bearer ordinary"},
			cookie:  "sid=scoped",
			auth:    "Bearer scoped",
			hasAuth: true,
		},
		{
			name:    "scoped authorization drops ordinary cookie",
			creds:   &fhttp.BrowserMediaCredentials{URL: rawURL, Authorization: "Bearer scoped"},
			header:  map[string]string{"Cookie": "ordinary=1"},
			auth:    "Bearer scoped",
			hasAuth: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := &base.Request{URL: rawURL, Extra: &fhttp.ReqExtra{
				Header:                  test.header,
				BrowserMediaCredentials: test.creds,
			}}
			f := buildFetcher()
			f.meta.Req = task
			req, err := f.buildRequest(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := browserMediaTestClient(t, f, origin).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			got := <-headers
			if got.Get("Cookie") != test.cookie || got.Get("Authorization") != test.auth {
				t.Fatalf("unexpected credential headers: cookie=%q authorization=%q", got.Get("Cookie"), got.Get("Authorization"))
			}
			_, hasAuth := got["Authorization"]
			if hasAuth != test.hasAuth {
				t.Fatalf("unexpected Authorization presence: %v", got)
			}
			if test.header["X-Keep"] != "" && got.Get("X-Keep") != test.header["X-Keep"] {
				t.Fatalf("ordinary header was lost: %v", got)
			}
		})
	}
}

func TestBrowserMediaCredentialsRejectCachedRedirectMismatch(t *testing.T) {
	rawURL := "https://media.example/file.mp4?asset=1"
	task := &base.Request{URL: rawURL, Extra: &fhttp.ReqExtra{BrowserMediaCredentials: &fhttp.BrowserMediaCredentials{
		URL: rawURL, Cookie: "sid=test", Authorization: "Bearer test",
	}}}
	f := &Fetcher{config: &config{}}
	for _, redirected := range []string{
		"https://media.example/other.mp4?asset=1",
		"https://cdn.example/file.mp4?asset=1",
		"https://media.example/file.mp4?asset=2",
	} {
		f.updateRedirectURL(redirected)
		if req, err := f.buildRequest(context.Background(), task); err == nil || req != nil {
			t.Fatalf("replayed credentials on cached redirect %q", redirected)
		}
	}
	f.updateRedirectURL("")
	if req, err := f.buildRequest(context.Background(), task); err != nil || req == nil {
		t.Fatalf("rejected exact original URL: %v", err)
	}
}

func TestBrowserMediaCredentialsRejectUnsafeRequests(t *testing.T) {
	validURL := "https://media.example/file.mp4?asset=1"
	tests := []struct {
		name          string
		rawURL        string
		credsURL      string
		cookie        string
		authorization string
		method        string
		body          string
		header        map[string]string
		skipVerify    bool
	}{
		{name: "plain HTTP", rawURL: "http://media.example/file.mp4?asset=1", cookie: "sid=test"},
		{name: "path mismatch", rawURL: validURL, credsURL: "https://media.example/other.mp4?asset=1", cookie: "sid=test"},
		{name: "query mismatch", rawURL: validURL, credsURL: "https://media.example/file.mp4?asset=2", cookie: "sid=test"},
		{name: "host mismatch", rawURL: validURL, credsURL: "https://cdn.example/file.mp4?asset=1", cookie: "sid=test"},
		{name: "userinfo", rawURL: "https://user:pass@media.example/file.mp4", cookie: "sid=test"},
		{name: "fragment", rawURL: "https://media.example/file.mp4#part", cookie: "sid=test"},
		{name: "empty fragment", rawURL: "https://media.example/file.mp4#", cookie: "sid=test"},
		{name: "URL whitespace", rawURL: "https://media.example/file.mp4?asset=a b", cookie: "sid=test"},
		{name: "POST", rawURL: validURL, cookie: "sid=test", method: http.MethodPost},
		{name: "GET with body", rawURL: validURL, cookie: "sid=test", body: "payload"},
		{name: "Host override", rawURL: validURL, cookie: "sid=test", header: map[string]string{"Host": "other.example"}},
		{name: "same Host header", rawURL: validURL, cookie: "sid=test", header: map[string]string{"Host": "media.example"}},
		{name: "empty credentials", rawURL: validURL},
		{name: "whitespace credential", rawURL: validURL, cookie: "   "},
		{name: "newline credential", rawURL: validURL, cookie: "sid=test\r\nX-Evil: 1"},
		{name: "control credential", rawURL: validURL, authorization: "Bearer\ttest"},
		{name: "oversized credential", rawURL: validURL, cookie: strings.Repeat("a", maxBrowserMediaCredentialValueLength+1)},
		{name: "invalid UTF-8 credential", rawURL: validURL, cookie: string([]byte{0xff, 'a'})},
		{name: "skip TLS verification", rawURL: validURL, cookie: "sid=test", skipVerify: true},
	}
	f := &Fetcher{config: &config{}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			credsURL := test.credsURL
			if credsURL == "" {
				credsURL = test.rawURL
			}
			cookie := test.cookie
			authorization := test.authorization
			if cookie == "" && authorization == "" && test.name != "empty credentials" &&
				test.name != "whitespace credential" && test.name != "oversized credential" {
				authorization = "Bearer test"
			}
			task := &base.Request{
				URL:            test.rawURL,
				SkipVerifyCert: test.skipVerify,
				Extra: &fhttp.ReqExtra{
					Method: test.method,
					Header: test.header,
					Body:   test.body,
					BrowserMediaCredentials: &fhttp.BrowserMediaCredentials{
						URL: credsURL, Cookie: cookie, Authorization: authorization,
					},
				},
			}
			if req, err := f.buildRequest(context.Background(), task); err == nil || req != nil {
				t.Fatalf("accepted unsafe scoped request %q", test.name)
			}
		})
	}

	t.Run("inherited SkipVerifyCert", func(t *testing.T) {
		task := &base.Request{URL: validURL, Extra: &fhttp.ReqExtra{BrowserMediaCredentials: &fhttp.BrowserMediaCredentials{
			URL: validURL, Cookie: "sid=test",
		}}}
		f := buildFetcher()
		f.meta.Req = &base.Request{URL: validURL, SkipVerifyCert: true}
		if req, err := f.buildRequest(context.Background(), task); err == nil || req != nil {
			t.Fatal("accepted scoped request while the fetcher skips TLS verification")
		}
	})

	t.Run("validation does not mutate request", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, validURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", "ordinary=1")
		req.Header.Set("Authorization", "Bearer ordinary")
		task := &base.Request{URL: validURL}
		creds := &fhttp.BrowserMediaCredentials{URL: validURL, Cookie: "sid=test\r\nX-Evil: 1"}
		if err := applyBrowserMediaCredentials(req, task, creds); err == nil {
			t.Fatal("accepted invalid credential value")
		}
		if req.Header.Get("Cookie") != "ordinary=1" || req.Header.Get("Authorization") != "Bearer ordinary" {
			t.Fatal("invalid credentials mutated request headers")
		}
		if req.Context().Value(browserMediaScopeKey{}) != nil {
			t.Fatal("invalid credentials marked the request as scoped")
		}
	})
}

func TestBrowserMediaCredentialsBlockRedirects(t *testing.T) {
	var (
		credentialed atomic.Int32
		missingCreds atomic.Int32
		sameHits     atomic.Int32
		crossHits    atomic.Int32
	)
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		crossHits.Add(1)
	}))
	defer other.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same-target":
			sameHits.Add(1)
		case "/same-redirect":
			if r.Header.Get("Cookie") == "sid=test" && r.Header.Get("Authorization") == "Bearer test" {
				credentialed.Add(1)
			} else {
				missingCreds.Add(1)
			}
			http.Redirect(w, r, "/same-target", http.StatusFound)
		case "/cross-redirect":
			if r.Header.Get("Cookie") == "sid=test" && r.Header.Get("Authorization") == "Bearer test" {
				credentialed.Add(1)
			} else {
				missingCreds.Add(1)
			}
			http.Redirect(w, r, other.URL+"/cross-target", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	for _, path := range []string{"/same-redirect", "/cross-redirect"} {
		rawURL := origin.URL + path
		task := &base.Request{URL: rawURL, Extra: &fhttp.ReqExtra{BrowserMediaCredentials: &fhttp.BrowserMediaCredentials{
			URL: rawURL, Cookie: "sid=test", Authorization: "Bearer test",
		}}}
		f := buildFetcher()
		f.meta.Req = task
		req, err := f.buildRequest(context.Background(), task)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := browserMediaTestClient(t, f, origin, other).Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil || !errors.Is(err, errBrowserMediaRedirect) {
			t.Fatalf("%s: expected blocked redirect, got %v", path, err)
		}
	}
	if credentialed.Load() != 2 || missingCreds.Load() != 0 {
		t.Fatalf("initial scoped requests: credentialed=%d missing=%d", credentialed.Load(), missingCreds.Load())
	}
	if sameHits.Load() != 0 || crossHits.Load() != 0 {
		t.Fatalf("redirect targets received requests: same=%d cross=%d", sameHits.Load(), crossHits.Load())
	}
}

func TestBrowserMediaCredentialsPreserveOrdinaryRedirects(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/middle", http.StatusFound)
		case "/middle":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		case "/final":
			_, _ = w.Write([]byte("ok"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	f := buildFetcher()
	task := &base.Request{URL: server.URL + "/start"}
	f.meta.Req = task
	req, err := f.buildRequest(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	client := f.buildClient()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	client.CloseIdleConnections()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "ok" || hits.Load() != 3 {
		t.Fatalf("ordinary redirect failed: status=%d body=%q err=%v hits=%d", resp.StatusCode, body, err, hits.Load())
	}

	var loopHits atomic.Int32
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopHits.Add(1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer loop.Close()
	loopTask := &base.Request{URL: loop.URL + "/loop"}
	loopFetcher := buildFetcher()
	loopFetcher.meta.Req = loopTask
	loopReq, err := loopFetcher.buildRequest(context.Background(), loopTask)
	if err != nil {
		t.Fatal(err)
	}
	loopClient := loopFetcher.buildClient()
	loopResp, err := loopClient.Do(loopReq)
	if loopResp != nil {
		loopResp.Body.Close()
	}
	loopClient.CloseIdleConnections()
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("ordinary redirect limit changed: err=%v hits=%d", err, loopHits.Load())
	}
}

func TestBrowserMediaCredentialsResolveFailsClosed(t *testing.T) {
	f := buildFetcher()
	f.retryUnit = time.Hour
	rawURL := "http://127.0.0.1:1/file.mp4"
	task := &base.Request{URL: rawURL, Extra: &fhttp.ReqExtra{BrowserMediaCredentials: &fhttp.BrowserMediaCredentials{
		URL: rawURL, Cookie: "sid=test",
	}}}
	done := make(chan error, 1)
	go func() {
		done <- f.Resolve(task)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Resolve accepted credentials for plain HTTP")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Resolve retried an invalid scoped request")
	}
}
