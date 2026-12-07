package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/weburz/burzblog/internal/auth"
	"github.com/weburz/burzblog/internal/store"
)

const password = "correct horse battery"

type harness struct {
	t      *testing.T
	ts     *httptest.Server
	store  *store.Store
	srv    *Server
	client *http.Client
	csrf   string
	token  string
}

func newHarness(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	hash, _ := auth.HashPassword(password)
	if _, err := s.CreateUser(ctx, "ada", hash, store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	a, err := auth.New(s)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, store: s}
	h.ts = httptest.NewUnstartedServer(nil)
	h.ts.Start()
	cfg := Config{
		Origin: h.ts.URL,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Panel: fstest.MapFS{
			"index.html":  {Data: []byte(`<html><script>window.__NUXT__={}</script><script type="application/json">{}</script><script src="/_nuxt/a.js"></script></html>`)},
			"_nuxt/a.js":  {Data: []byte("console.log(1)")},
			"favicon.svg": {Data: []byte("<svg/>")},
		},
		Version: "test",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := New(cfg, s, a)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = srv
	h.ts.Config.Handler = srv.Handler()
	t.Cleanup(func() { srv.Close(context.Background()); h.ts.Close() })
	jar, _ := cookiejar.New(nil)
	h.client = &http.Client{Jar: jar}
	return h
}

// do sends a request as the browser panel would: same Origin, CSRF header.
func (h *harness) do(method, path string, body any) (*http.Response, map[string]any) {
	h.t.Helper()
	var r io.Reader
	if s, ok := body.(string); ok {
		r = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		r = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, h.ts.URL+path, r)
	if body != nil {
		if _, ok := body.(string); !ok {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	req.Header.Set("Origin", h.ts.URL)
	if h.csrf != "" {
		req.Header.Set("X-CSRF-Token", h.csrf)
	}
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return resp, out
}

func (h *harness) login() {
	h.t.Helper()
	resp, out := h.do("POST", "/api/login", map[string]string{"username": "ada", "password": password})
	if resp.StatusCode != 200 {
		h.t.Fatalf("login = %d %v", resp.StatusCode, out)
	}
	h.csrf = out["csrf"].(string)
}

func errCode(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return ""
}

func TestSessionLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	if _, out := h.do("GET", "/api/session", nil); out["authenticated"] != false {
		t.Errorf("anonymous session = %v", out)
	}
	if resp, out := h.do("POST", "/api/login", map[string]string{"username": "ada", "password": "nope"}); resp.StatusCode != 401 || errCode(out) != "credentials" {
		t.Errorf("bad login = %d %v", resp.StatusCode, out)
	}
	h.login()
	cookies := h.client.Jar.Cookies(mustURL(h.ts.URL))
	if len(cookies) != 2 || h.cookie("burzblog_session") == "" || h.cookie("burzblog_device") == "" {
		t.Errorf("cookies = %v, want a session and a known-browser cookie", cookies)
	}
	if _, out := h.do("GET", "/api/session", nil); out["authenticated"] != true || out["csrf"] != h.csrf || out["username"] != "ada" {
		t.Errorf("session = %v", out)
	}
	h.do("POST", "/api/logout", nil)
	if resp, _ := h.do("GET", "/api/posts", nil); resp.StatusCode != 401 {
		t.Errorf("after logout = %d", resp.StatusCode)
	}
	if h.cookie("burzblog_session") != "" || h.cookie("burzblog_device") == "" {
		t.Errorf("cookies after logout = %v, want only the known-browser cookie", h.client.Jar.Cookies(mustURL(h.ts.URL)))
	}
}

// cookie returns the value of the named cookie the test browser holds.
func (h *harness) cookie(name string) string {
	for _, c := range h.client.Jar.Cookies(mustURL(h.ts.URL)) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func TestBrowserMutationsNeedOriginAndCSRF(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	csrf := h.csrf
	h.csrf = ""
	if resp, out := h.do("POST", "/api/posts", map[string]string{"title": "x"}); resp.StatusCode != 403 || errCode(out) != "csrf" {
		t.Errorf("no CSRF = %d %v", resp.StatusCode, out)
	}
	h.csrf = csrf

	req, _ := http.NewRequest("POST", h.ts.URL+"/api/posts", strings.NewReader(`{"title":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Origin", "https://evil.example")
	resp, _ := h.client.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("foreign origin = %d", resp.StatusCode)
	}

	req, _ = http.NewRequest("POST", h.ts.URL+"/api/login", strings.NewReader(`{"username":"ada","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("login without Origin = %d", resp.StatusCode)
	}
}

func TestPostLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	h.login()

	resp, out := h.do("POST", "/api/posts", map[string]string{"title": "Hello, World!"})
	if resp.StatusCode != 201 || out["slug"] != "hello-world" || out["version"] != 1.0 || out["updatedBy"] != "ada" {
		t.Fatalf("create = %d %v", resp.StatusCode, out)
	}
	if resp, out := h.do("POST", "/api/posts", map[string]string{"title": "Hello world"}); resp.StatusCode != 409 || errCode(out) != "slug_taken" {
		t.Errorf("duplicate = %d %v", resp.StatusCode, out)
	}
	if resp, out := h.do("POST", "/api/posts", map[string]string{"title": ""}); resp.StatusCode != 422 {
		t.Errorf("empty title = %d %v", resp.StatusCode, out)
	}

	save := map[string]any{"version": 1, "title": "Hello, World!", "body": "# Hi\n", "description": "A greeting"}
	if resp, out := h.do("PUT", "/api/posts/hello-world", save); resp.StatusCode != 200 || out["version"] != 2.0 {
		t.Fatalf("save = %d %v", resp.StatusCode, out)
	}
	resp, out = h.do("PUT", "/api/posts/hello-world", save)
	if resp.StatusCode != 409 || errCode(out) != "conflict" {
		t.Fatalf("stale save = %d %v", resp.StatusCode, out)
	}
	if cur, ok := out["current"].(map[string]any); !ok || cur["version"] != 2.0 {
		t.Errorf("conflict did not include the current post: %v", out)
	}

	if resp, out := h.do("POST", "/api/posts/hello-world/publish", map[string]any{"version": 2}); resp.StatusCode != 200 || out["status"] != "published" || out["publishedOn"] == nil {
		t.Fatalf("publish = %d %v", resp.StatusCode, out)
	}
	if resp, out := h.do("POST", "/api/posts/hello-world/publish", map[string]any{"version": 3}); resp.StatusCode != 422 {
		t.Errorf("publish twice = %d %v", resp.StatusCode, out)
	}
	if resp, _ := h.do("DELETE", "/api/posts/hello-world?version=3", nil); resp.StatusCode != 409 {
		t.Errorf("delete published = %d", resp.StatusCode)
	}

	_, list := h.do("GET", "/api/posts?q=hello", nil)
	items := list["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["words"] != 1.0 {
		t.Errorf("list = %v", list)
	}
	if counts := list["counts"].(map[string]any); counts["published"] != 1.0 {
		t.Errorf("counts = %v", counts)
	}

	if resp, out := h.do("GET", "/api/posts?sort=title", nil); resp.StatusCode != 200 || out["items"] == nil {
		t.Errorf("sort=title = %d %v", resp.StatusCode, out)
	}
	if resp, out := h.do("GET", "/api/posts?sort=words", nil); resp.StatusCode != 422 || out["error"].(map[string]any)["code"] != "validation" {
		t.Errorf("sort=words = %d %v", resp.StatusCode, out)
	}

	_, revs := h.do("GET", "/api/posts/hello-world/revisions", nil)
	if n := len(revs["items"].([]any)); n != 2 {
		t.Errorf("revisions = %d, want 2", n)
	}
	if resp, out := h.do("POST", "/api/posts/hello-world/revisions/1/restore", map[string]any{"version": 3}); resp.StatusCode != 200 || out["body"] != "" || out["status"] != "published" {
		t.Errorf("restore = %d %v", resp.StatusCode, out)
	}

	h.do("POST", "/api/posts/hello-world/archive", map[string]any{"version": 4})
	if resp, out := h.do("DELETE", "/api/posts/hello-world?version=5", nil); resp.StatusCode != 200 {
		t.Errorf("delete archived = %d %v", resp.StatusCode, out)
	}
	if resp, _ := h.do("GET", "/api/posts/hello-world", nil); resp.StatusCode != 404 {
		t.Errorf("deleted post still there: %d", resp.StatusCode)
	}
}

func TestPreview(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	_, out := h.do("POST", "/api/preview", map[string]string{"markdown": "**hi** <script>x</script>"})
	if html := out["html"].(string); !strings.Contains(html, "<strong>hi</strong>") || strings.Contains(html, "<script") {
		t.Errorf("preview = %q", html)
	}
}

func TestPreviewLimits(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	wide := "|" + strings.Repeat(" a |", 2000) + "\n|" + strings.Repeat("---|", 2000) + "\n|" + strings.Repeat(" b |", 2000) + "\n"
	resp, out := h.do("POST", "/api/preview", map[string]string{"markdown": "# Title\n\n" + wide})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("wide table status = %d, want 422", resp.StatusCode)
	}
	e, _ := out["error"].(map[string]any)
	if e["code"] != "preview_limit" || !strings.Contains(e["detail"].(string), "The table on line 4 has 2000 columns") {
		t.Errorf("wide table error = %v", e)
	}
	resp, _ = h.do("POST", "/api/preview", map[string]string{"markdown": strings.Repeat("> ", 100) + "x"})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("deep nesting status = %d, want 422", resp.StatusCode)
	}
	resp, _ = h.do("POST", "/api/preview", map[string]string{"markdown": "| a | b |\n|---|---|\n| 1 | 2 |\n"})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("normal table status = %d, want 200", resp.StatusCode)
	}
}

func TestCLITokenAndMarkdown(t *testing.T) {
	h := newHarness(t, nil)
	// No Origin, like the CLI.
	req, _ := http.NewRequest("POST", h.ts.URL+"/api/auth/token", strings.NewReader(`{"username":"ada","password":"`+password+`","name":"laptop"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tok map[string]any
	json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()
	if resp.StatusCode != 201 || !strings.HasPrefix(tok["secret"].(string), "bzb_") || tok["scope"] != "write" {
		t.Fatalf("token = %d %v", resp.StatusCode, tok)
	}
	h.token = tok["secret"].(string)
	h.client = http.DefaultClient

	doc := "---\ntitle: From the terminal\nsitemap:\n  priority: 1\n---\n\nWritten in vim.\n"
	if resp, out := h.do("PUT", "/api/posts/terminal/markdown", doc); resp.StatusCode != 428 {
		t.Errorf("PUT without If-Match = %d %v", resp.StatusCode, out)
	}
	req, _ = http.NewRequest("PUT", h.ts.URL+"/api/posts/terminal/markdown", strings.NewReader(doc))
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("If-None-Match", "*")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 201 || resp.Header.Get("ETag") != `"1"` {
		t.Fatalf("create from markdown = %d %v", resp.StatusCode, resp.Header)
	}

	req, _ = http.NewRequest("GET", h.ts.URL+"/api/posts/terminal/markdown", nil)
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, _ = http.DefaultClient.Do(req)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(got), "Written in vim.") || !strings.Contains(string(got), "priority: 1") || resp.Header.Get("ETag") != `"1"` {
		t.Errorf("GET markdown = %q %v", got, resp.Header)
	}

	edited := strings.Replace(string(got), "vim", "neovim", 1)
	put := func(version string) int {
		req, _ := http.NewRequest("PUT", h.ts.URL+"/api/posts/terminal/markdown", strings.NewReader(edited))
		req.Header.Set("Authorization", "Bearer "+h.token)
		req.Header.Set("If-Match", version)
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := put(`"1"`); code != 200 {
		t.Errorf("PUT markdown = %d", code)
	}
	if code := put(`"1"`); code != 409 {
		t.Errorf("stale PUT markdown = %d", code)
	}
	req, _ = http.NewRequest("PUT", h.ts.URL+"/api/posts/terminal/markdown", strings.NewReader(strings.Replace(edited, "title:", "slug: other\ntitle:", 1)))
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("If-Match", `"2"`)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 422 {
		t.Errorf("mismatched frontmatter slug = %d", resp.StatusCode)
	}
	if resp, out := h.do("PUT", "/api/posts/terminal/markdown", "no frontmatter"); resp.StatusCode != 422 {
		t.Errorf("invalid document = %d %v", resp.StatusCode, out)
	}
}

func TestExportAndScopes(t *testing.T) {
	var hits atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer hook.Close()
	deployDelay = 10 * time.Millisecond
	h := newHarness(t, func(c *Config) { c.DeployHook = hook.URL })
	h.login()
	h.do("POST", "/api/posts", map[string]string{"title": "Draft only"})
	h.do("POST", "/api/posts", map[string]string{"title": "Live"})
	h.do("POST", "/api/posts/live/publish", map[string]any{"version": 1})

	_, out := h.do("POST", "/api/tokens", map[string]string{"name": "vercel", "scope": "export"})
	secret := out["secret"].(string)

	req, _ := http.NewRequest("GET", h.ts.URL+"/api/export.tar.gz", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("export = %v %v", err, resp)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
		body, _ := io.ReadAll(tr)
		if hdr.Name == "redirects.json" {
			continue
		}
		if !strings.Contains(string(body), "status: published") {
			t.Errorf("%s is not published: %s", hdr.Name, body)
		}
	}
	resp.Body.Close()
	if len(names) != 2 || names[0] != "live.md" || names[1] != "redirects.json" {
		t.Errorf("export files = %v", names)
	}

	req, _ = http.NewRequest("GET", h.ts.URL+"/api/posts", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("export token listing posts = %d", resp.StatusCode)
	}

	resp, _ = http.Get(h.ts.URL + "/api/export.tar.gz")
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("anonymous export = %d", resp.StatusCode)
	}

	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Errorf("deploy hook hits = %d, want 1 (only the publish)", hits.Load())
	}
	_, settings := h.do("GET", "/api/settings", nil)
	if strings.Contains(settings["_raw"].(string), hook.URL) {
		t.Error("settings leaked the deploy hook URL")
	}

	_, list := h.do("GET", "/api/tokens", nil)
	items := list["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["secret"] != nil {
		t.Errorf("token list = %v", list)
	}
	id := items[0].(map[string]any)["id"].(float64)
	if resp, _ := h.do("DELETE", "/api/tokens/"+jsonInt(id), nil); resp.StatusCode != 200 {
		t.Errorf("revoke = %d", resp.StatusCode)
	}
}

// readArchive returns the entries of a gzipped tar by name.
func readArchive(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		files[hdr.Name] = string(body)
	}
}

func TestBackup(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.Version = "1.2.3" })
	h.login()
	h.do("POST", "/api/posts", map[string]string{"title": "Just a draft"})
	h.do("POST", "/api/posts", map[string]string{"title": "Live"})
	h.do("POST", "/api/posts/live/publish", map[string]any{"version": 1})
	h.do("POST", "/api/posts", map[string]string{"title": "Old"})
	h.do("POST", "/api/posts/old/archive", map[string]any{"version": 1})

	// A signed-in browser needs neither Origin nor CSRF to read.
	req, _ := http.NewRequest("GET", h.ts.URL+"/api/backup.tar.gz", nil)
	resp, err := h.client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("session backup = %v %v", err, resp)
	}
	defer resp.Body.Close()
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "burzblog-backup-"+time.Now().UTC().Format("2006-01-02")+".tar.gz") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	files := readArchive(t, resp.Body)
	if len(files) != 4 {
		t.Errorf("entries = %v", files)
	}
	for name, status := range map[string]string{
		"draft/just-a-draft.md": "status: draft", "published/live.md": "status: published", "archived/old.md": "status: draft",
	} {
		if body, ok := files[name]; !ok || !strings.Contains(body, status) {
			t.Errorf("%s = %q (want %q)", name, body, status)
		}
	}
	readme := files["README.txt"]
	for _, want := range []string{"1.2.3", time.Now().UTC().Format("2006-01-02"), "burzblog push"} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.txt lacks %q: %s", want, readme)
		}
	}

	// A write token works.
	_, out := h.do("POST", "/api/tokens", map[string]string{"name": "laptop", "scope": "write"})
	req, _ = http.NewRequest("GET", h.ts.URL+"/api/backup.tar.gz", nil)
	req.Header.Set("Authorization", "Bearer "+out["secret"].(string))
	resp2, err := http.DefaultClient.Do(req)
	if err != nil || resp2.StatusCode != 200 {
		t.Fatalf("write token backup = %v %v", err, resp2)
	}
	if got := readArchive(t, resp2.Body); len(got) != 4 {
		t.Errorf("write token entries = %v", got)
	}
	resp2.Body.Close()

	// An export token is refused.
	_, out = h.do("POST", "/api/tokens", map[string]string{"name": "vercel", "scope": "export"})
	req, _ = http.NewRequest("GET", h.ts.URL+"/api/backup.tar.gz", nil)
	req.Header.Set("Authorization", "Bearer "+out["secret"].(string))
	resp3, _ := http.DefaultClient.Do(req)
	resp3.Body.Close()
	if resp3.StatusCode != 403 {
		t.Errorf("export token backup = %d, want 403", resp3.StatusCode)
	}

	resp4, _ := http.Get(h.ts.URL + "/api/backup.tar.gz")
	resp4.Body.Close()
	if resp4.StatusCode != 401 {
		t.Errorf("anonymous backup = %d, want 401", resp4.StatusCode)
	}
}

func TestPanelAndHeaders(t *testing.T) {
	h := newHarness(t, nil)
	resp, err := http.Get(h.ts.URL + "/posts/anything")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(string(body), "__NUXT__") || !strings.Contains(csp, "'sha256-") || strings.Count(csp, "sha256-") != 1 {
		t.Errorf("SPA fallback: body %q csp %q", body, csp)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("security headers = %v", resp.Header)
	}
	resp, _ = http.Get(h.ts.URL + "/settings/index.html")
	resp.Body.Close()
	if resp.Header.Get("Content-Security-Policy") == "" {
		t.Error("a generated HTML file was served without the CSP")
	}
	resp, _ = http.Get(h.ts.URL + "/_nuxt/a.js")
	resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("asset caching = %q", resp.Header.Get("Cache-Control"))
	}
	resp, _ = http.Get(h.ts.URL + "/_nuxt/missing.js")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("missing asset = %d", resp.StatusCode)
	}
	resp, _ = http.Get(h.ts.URL + "/api/nope")
	resp.Body.Close()
	if resp.StatusCode != 404 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("unknown API = %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = http.Get(h.ts.URL + "/healthz")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("healthz = %d", resp.StatusCode)
	}
}

func TestParseOrigin(t *testing.T) {
	for _, ok := range []string{"https://blog.example.com", "http://127.0.0.1:8080", "https://x.dev/"} {
		if _, err := ParseOrigin(ok); err != nil {
			t.Errorf("ParseOrigin(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "blog.example.com", "ftp://x", "https://x/sub", "https://u:p@x"} {
		if _, err := ParseOrigin(bad); err == nil {
			t.Errorf("ParseOrigin(%q) accepted", bad)
		}
	}
}

func TestParseOriginNormalizes(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Blog.Example.com":      "https://blog.example.com",
		"HTTPS://blog.example.com:443":  "https://blog.example.com",
		"http://Blog.Example.com:80/":   "http://blog.example.com",
		"https://blog.example.com:8443": "https://blog.example.com:8443",
		"http://blog.example.com:443":   "http://blog.example.com:443",
		"http://[::1]:80":               "http://[::1]",
	} {
		u, err := ParseOrigin(raw)
		if err != nil {
			t.Errorf("ParseOrigin(%q) = %v", raw, err)
			continue
		}
		if u.String() != want {
			t.Errorf("ParseOrigin(%q) = %q, want %q", raw, u, want)
		}
	}
	for _, bad := range []string{"https://x?a=b", "https://x/#top", "https://x/sub/", "https://x:/", "https://x:99999"} {
		if _, err := ParseOrigin(bad); err == nil {
			t.Errorf("ParseOrigin(%q) accepted", bad)
		}
	}
}

func TestSameOriginNormalizesBothSides(t *testing.T) {
	for _, tc := range []struct {
		configured, header string
		want               bool
	}{
		{"https://Blog.Example.com:443", "https://blog.example.com", true},
		{"https://blog.example.com", "https://BLOG.example.com:443", true},
		{"http://blog.example.com:80", "http://blog.example.com", true},
		{"https://blog.example.com", "https://blog.example.com/", false},
		{"https://blog.example.com", "https://blog.example.com.evil.example", false},
		{"https://blog.example.com", "https://evil.example", false},
		{"https://blog.example.com", "http://blog.example.com", false},
		{"https://blog.example.com", "https://blog.example.com:8443", false},
		{"https://blog.example.com", "null", false},
		{"https://blog.example.com", "", false},
	} {
		origin, err := ParseOrigin(tc.configured)
		if err != nil {
			t.Fatal(err)
		}
		s := &Server{origin: origin}
		r := httptest.NewRequest("POST", "/api/login", nil)
		if tc.header != "" {
			r.Header.Set("Origin", tc.header)
		}
		if got := s.sameOrigin(r); got != tc.want {
			t.Errorf("configured %q, Origin %q = %v, want %v", tc.configured, tc.header, got, tc.want)
		}
	}
}

// A JSON PUT replaces the post, so leaving publishedOn out clears it; sending
// back the value that was read keeps it (documented in docs/api.md).
func TestPutWithoutPublishedOnClearsIt(t *testing.T) {
	h, _ := scheduleHarness(t, nil)
	slug := h.draft("Dated")
	_, out := h.do("GET", "/api/posts/"+slug, nil)
	date := "2020-05-01T10:00:00Z"
	resp, out := h.do("PUT", "/api/posts/"+slug, map[string]any{"version": out["version"], "title": "Dated", "publishedOn": date})
	if resp.StatusCode != 200 || out["publishedOn"] != date {
		t.Fatalf("save with publishedOn = %d %v", resp.StatusCode, out)
	}
	resp, out = h.do("PUT", "/api/posts/"+slug, map[string]any{"version": out["version"], "title": "Dated", "description": "x", "publishedOn": date})
	if resp.StatusCode != 200 || out["publishedOn"] != date {
		t.Errorf("save that sends publishedOn back = %d %v, want it kept", resp.StatusCode, out)
	}
	resp, out = h.do("PUT", "/api/posts/"+slug, map[string]any{"version": out["version"], "title": "Dated", "description": "y"})
	if resp.StatusCode != 200 || out["publishedOn"] != nil {
		t.Errorf("save without publishedOn = %d %v, want it cleared", resp.StatusCode, out)
	}
}

func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

func jsonInt(f float64) string {
	return strconv.FormatInt(int64(f), 10)
}

func TestMarkdownStatusRules(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	h.do("POST", "/api/posts", map[string]string{"title": "Live"})
	h.do("POST", "/api/posts/live/publish", map[string]any{"version": 1})
	put := func(doc, version string) *http.Response {
		req, _ := http.NewRequest("PUT", h.ts.URL+"/api/posts/live/markdown", strings.NewReader(doc))
		req.Header.Set("Origin", h.ts.URL)
		req.Header.Set("X-CSRF-Token", h.csrf)
		req.Header.Set("If-Match", version)
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := put("---\ntitle: Live\n---\n\nNo status line.\n", `"2"`); resp.StatusCode != 200 {
		t.Fatalf("save without status = %d", resp.StatusCode)
	}
	if _, out := h.do("GET", "/api/posts/live", nil); out["status"] != "published" {
		t.Errorf("a file without a status line unpublished the post: %v", out["status"])
	}
	h.do("POST", "/api/posts/live/archive", map[string]any{"version": 3})
	if resp := put("---\ntitle: Live\nstatus: published\n---\n", `"4"`); resp.StatusCode != 422 {
		t.Errorf("archived to published from a file = %d, want 422", resp.StatusCode)
	}
}

func TestRevisionListSummarizesChanges(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	if resp, out := h.do("POST", "/api/posts", map[string]any{"title": "Hello", "slug": "hello"}); resp.StatusCode != 201 {
		t.Fatalf("create = %d %v", resp.StatusCode, out)
	}
	save := func(version int, change map[string]any) {
		t.Helper()
		body := map[string]any{"version": version, "slug": "hello", "title": "Hello", "description": "", "body": "",
			"coverUrl": "", "coverAlt": "", "extra": "", "publishedOn": nil, "updatedOn": nil}
		for k, v := range change {
			body[k] = v
		}
		if resp, out := h.do("PUT", "/api/posts/hello", body); resp.StatusCode != 200 {
			t.Fatalf("save v%d = %d %v", version, resp.StatusCode, out)
		}
	}
	save(1, map[string]any{"body": "one two three", "description": "short"})
	save(2, map[string]any{"body": "one two three four", "description": "short"})

	resp, out := h.do("GET", "/api/posts/hello/revisions", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("list = %d %v", resp.StatusCode, out)
	}
	items := out["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	newest, oldest := items[0].(map[string]any), items[1].(map[string]any)
	if newest["version"] != 2.0 || newest["words"] != 3.0 || oldest["words"] != 0.0 || newest["title"] != "Hello" || newest["slug"] != "hello" {
		t.Errorf("revision states = %v", items)
	}
	current := out["current"].(map[string]any)
	if current["words"] != 4.0 || current["status"] != "draft" {
		t.Errorf("current = %v", current)
	}
	if newest["descriptionDigest"] != current["descriptionDigest"] || oldest["descriptionDigest"] == newest["descriptionDigest"] {
		t.Errorf("description digests: %v %v %v", oldest, newest, current)
	}
	if newest["coverDigest"] != current["coverDigest"] || newest["settingsDigest"] != current["settingsDigest"] {
		t.Errorf("unchanged fields differ: %v %v", newest, current)
	}
	if _, has := newest["body"]; has {
		t.Errorf("list leaks bodies: %v", newest)
	}

	if resp, _ := h.do("GET", "/api/posts/missing/revisions", nil); resp.StatusCode != 404 {
		t.Errorf("missing post revisions = %d", resp.StatusCode)
	}
}

// issueToken mints a token as the signed-in browser and returns its secret.
func (h *harness) issueToken(scope string) string {
	h.t.Helper()
	resp, out := h.do("POST", "/api/tokens", map[string]string{"name": scope, "scope": scope})
	if resp.StatusCode != 201 && resp.StatusCode != 200 {
		h.t.Fatalf("create %s token = %d %v", scope, resp.StatusCode, out)
	}
	return out["secret"].(string)
}

// as sends a request with only a bearer token: no cookie, no CSRF.
func (h *harness) as(secret, method, path string) (*http.Response, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.ts.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp, out
}

// secondBrowser returns a client with its own cookie jar on the same server.
func (h *harness) secondBrowser() *harness {
	jar, _ := cookiejar.New(nil)
	return &harness{t: h.t, ts: h.ts, store: h.store, client: &http.Client{Jar: jar}}
}

func TestExportTokenOnlyReadsPublishedContent(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	exportSecret := h.issueToken(store.ScopeExport)
	writeSecret := h.issueToken(store.ScopeWrite)

	// Every route in routes() that reads the caller. /api/login, /api/logout
	// and /api/auth/token ignore bearer tokens, and /healthz and the panel are
	// public, so they are not listed.
	routes := []struct {
		method, path string
		export       int // status for an export token
	}{
		{"GET", "/api/export.tar.gz", 200},
		{"GET", "/api/content/posts", 200},
		{"GET", "/api/content/redirects", 200},
		{"GET", "/api/session", 200}, // anonymous, see TestExportTokenIsAnonymousOnSession
		{"GET", "/api/tokens", 403},
		{"POST", "/api/tokens", 403},
		{"DELETE", "/api/tokens/999999", 403},
		{"POST", "/api/account/password", 403},
		{"GET", "/api/settings", 403},
		{"POST", "/api/deploy", 403},
		{"GET", "/api/posts", 403},
		{"POST", "/api/posts", 403},
		{"GET", "/api/posts/x", 403},
		{"PUT", "/api/posts/x", 403},
		{"DELETE", "/api/posts/x", 403},
		{"POST", "/api/posts/x/publish", 403},
		{"GET", "/api/posts/x/markdown", 403},
		{"PUT", "/api/posts/x/markdown", 403},
		{"GET", "/api/posts/x/revisions", 403},
		{"GET", "/api/posts/x/revisions/1", 403},
		{"POST", "/api/posts/x/revisions/1/restore", 403},
		{"GET", "/api/posts/x/redirects", 403},
		{"DELETE", "/api/posts/x/redirects/y", 403},
		{"POST", "/api/preview", 403},
		{"GET", "/api/backup.tar.gz", 403},
		{"GET", "/api/media", 403},
		{"POST", "/api/media", 403},
		{"DELETE", "/api/media/1", 403},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			resp, out := h.as(exportSecret, rt.method, rt.path)
			if resp.StatusCode != rt.export {
				t.Errorf("export token = %d %v, want %d", resp.StatusCode, out, rt.export)
			}
			if rt.export == 403 && errCode(out) != "scope" {
				t.Errorf("error code = %q, want scope", errCode(out))
			}
			if rt.export == 403 {
				// The same route accepts a write token (it may still answer
				// 404 or 400 for the made-up post).
				if resp, _ := h.as(writeSecret, rt.method, rt.path); resp.StatusCode == 401 || resp.StatusCode == 403 {
					t.Errorf("write token = %d, want it allowed", resp.StatusCode)
				}
			}
		})
	}
}

func TestExportTokenIsAnonymousOnSession(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	exportSecret := h.issueToken(store.ScopeExport)
	writeSecret := h.issueToken(store.ScopeWrite)

	_, out := h.as(exportSecret, "GET", "/api/session")
	if out["authenticated"] != false || out["username"] != nil {
		t.Errorf("export token session = %v, want anonymous", out)
	}
	_, out = h.as(writeSecret, "GET", "/api/session")
	if out["authenticated"] != true || out["username"] != "ada" {
		t.Errorf("write token session = %v", out)
	}
	_, out = h.do("GET", "/api/session", nil)
	if out["authenticated"] != true || out["csrf"] == nil {
		t.Errorf("browser session = %v", out)
	}
}

func TestPasswordChangeRevokesWriteTokens(t *testing.T) {
	h := newHarness(t, nil)
	h.login()
	writeSecret := h.issueToken(store.ScopeWrite)
	exportSecret := h.issueToken(store.ScopeExport)

	other := h.secondBrowser()
	if resp, out := other.do("POST", "/api/login", map[string]string{"username": "ada", "password": password}); resp.StatusCode != 200 {
		t.Fatalf("second login = %d %v", resp.StatusCode, out)
	}

	resp, out := h.do("POST", "/api/account/password", map[string]string{"current": "wrong wrong wrong", "next": "a brand new password"})
	if resp.StatusCode != 400 {
		t.Fatalf("wrong current password = %d %v", resp.StatusCode, out)
	}
	if resp, _ := h.as(writeSecret, "GET", "/api/posts"); resp.StatusCode != 200 {
		t.Errorf("failed change revoked the write token: %d", resp.StatusCode)
	}

	resp, out = h.do("POST", "/api/account/password", map[string]string{"current": password, "next": "a brand new password"})
	if resp.StatusCode != 200 {
		t.Fatalf("change password = %d %v", resp.StatusCode, out)
	}
	if resp, _ := h.as(writeSecret, "GET", "/api/posts"); resp.StatusCode != 401 {
		t.Errorf("write token after change = %d, want 401", resp.StatusCode)
	}
	if resp, _ := h.as(exportSecret, "GET", "/api/export.tar.gz"); resp.StatusCode != 200 {
		t.Errorf("export token after change = %d, want 200", resp.StatusCode)
	}
	if resp, _ := h.do("GET", "/api/posts", nil); resp.StatusCode != 200 {
		t.Errorf("current browser after change = %d, want 200", resp.StatusCode)
	}
	if _, out := other.do("GET", "/api/session", nil); out["authenticated"] != false {
		t.Errorf("other browser after change = %v, want signed out", out)
	}
	_, list := h.do("GET", "/api/tokens", nil)
	items := list["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["scope"] != store.ScopeExport {
		t.Errorf("tokens after change = %v, want only the export token", items)
	}
}

func TestBusyReply(t *testing.T) {
	w := httptest.NewRecorder()
	busy(w)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Errorf("busy = %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || errCode(out) != "busy" {
		t.Errorf("busy body = %s (%v)", w.Body.String(), err)
	}
	if msg := out["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "Try again") {
		t.Errorf("busy message %q does not say what to do", msg)
	}
}
