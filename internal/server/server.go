// Package server is BurzBlog's HTTP layer: the JSON API under /api, the
// embedded browser panel, security headers and the reader deploy hook.
package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/weburz/burzblog/internal/auth"
	"github.com/weburz/burzblog/internal/media"
	"github.com/weburz/burzblog/internal/store"
)

// Config describes one BurzBlog instance.
type Config struct {
	// Origin is the public URL people open, e.g. https://blog.example.com.
	// Browser mutations must come from it.
	Origin string
	// DeployHook is POSTed after published content changes (optional).
	DeployHook string
	// SiteURL is the public address of the website that serves the posts,
	// e.g. https://example.com. Feeds and the sitemap need it for absolute
	// links; without it they answer 409 and the export leaves them out.
	SiteURL string
	// SiteTitle, SiteDescription and SiteLanguage describe the website in
	// feeds. They default to the site's host, the title and "en".
	SiteTitle, SiteDescription, SiteLanguage string
	// PostPath is where a post lives on the website, with {slug} in it
	// (default /blog/{slug}). TagPath, with {tag}, adds tag pages to the
	// sitemap when set.
	PostPath, TagPath string
	// Media keeps uploaded files. Nil turns uploads off.
	Media media.Storage
	// MaxUpload is the largest accepted upload in bytes (default
	// DefaultMaxUpload).
	MaxUpload int64
	// Panel is the built browser panel (index.html and _nuxt/). Nil serves
	// a short notice instead.
	Panel fs.FS
	// CheckUpdates turns on the daily look for a newer release on GitHub.
	// Off, BurzBlog never contacts anyone.
	CheckUpdates bool
	// Version is reported by /healthz.
	Version string
	Logger  *slog.Logger
	// SnapshotSchedule reports the automatic snapshots to admins; nil when
	// they are off.
	SnapshotSchedule func() any

	// updateURL replaces the release address in tests.
	updateURL string
}

// Server handles HTTP requests.
type Server struct {
	cfg       Config
	origin    *url.URL
	site      *site
	store     *store.Store
	auth      *auth.Service
	panel     *panel
	deploy    *deployer
	scheduler *scheduler
	updates   *updateChecker
	log       *slog.Logger
	mux       *http.ServeMux
	// mediaMu keeps an upload and a delete of the same bytes from
	// interleaving, which could leave a record whose file was just removed.
	mediaMu sync.Mutex
}

// New builds a Server.
func New(cfg Config, s *store.Store, a *auth.Service) (*Server, error) {
	origin, err := ParseOrigin(cfg.Origin)
	if err != nil {
		return nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	srv := &Server{cfg: cfg, origin: origin, store: s, auth: a, log: cfg.Logger, mux: http.NewServeMux()}
	if srv.panel, err = newPanel(cfg.Panel); err != nil {
		return nil, err
	}
	if cfg.DeployHook != "" {
		hook, err := url.Parse(cfg.DeployHook)
		if err != nil || (hook.Scheme != "https" && hook.Scheme != "http") || hook.Host == "" {
			return nil, errors.New("deploy hook must be a full http(s) URL")
		}
	}
	if srv.site, err = newSite(cfg); err != nil {
		return nil, err
	}
	srv.deploy = newDeployer(cfg.DeployHook, cfg.Logger)
	srv.scheduler = newScheduler()
	srv.updates = newUpdateChecker(cfg)
	srv.routes()
	return srv, nil
}

// ParseOrigin validates a public origin like https://blog.example.com and
// normalizes it: the scheme and host are lowercased, the default port (443 for
// https, 80 for http) and any trailing slash are dropped. A path, query,
// fragment or userinfo is refused.
func ParseOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.Contains(raw, "#") || u.User != nil {
		return nil, fmt.Errorf("origin must look like https://blog.example.com, with no path, query or login, got %q", raw)
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("origin must look like https://blog.example.com, with a port number after any colon, got %q", raw)
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("origin must look like https://blog.example.com, with a port from 1 to 65535, got %q", raw)
		}
	}
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return &url.URL{Scheme: u.Scheme, Host: host}, nil
}

// Close waits for the scheduler to stop (its context must be cancelled), then
// flushes a pending deploy.
func (s *Server) Close(ctx context.Context) {
	done := make(chan struct{})
	go func() { s.scheduler.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	s.deploy.close(ctx)
}

// Handler returns the root handler with every middleware applied.
func (s *Server) Handler() http.Handler {
	return s.recover(s.headers(s.mux))
}

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /healthz", s.healthz)

	m.HandleFunc("GET /api/session", s.withIdentity(s.session))
	m.HandleFunc("GET /api/setup", s.setupStatus)
	m.HandleFunc("POST /api/setup", s.setup)
	m.HandleFunc("POST /api/login", s.login)
	m.HandleFunc("POST /api/login/totp", s.loginTOTP)
	m.HandleFunc("POST /api/logout", s.logout)
	m.HandleFunc("POST /api/auth/token", s.issueCLIToken)

	m.HandleFunc("GET /api/tokens", s.write(s.listTokens))
	m.HandleFunc("POST /api/tokens", s.write(s.createToken))
	m.HandleFunc("DELETE /api/tokens/{id}", s.write(s.deleteToken))
	m.HandleFunc("POST /api/account/password", s.write(s.changePassword))
	m.HandleFunc("GET /api/account/2fa", s.write(s.twoFactorStatus))
	m.HandleFunc("POST /api/account/2fa/start", s.write(s.twoFactorStart))
	m.HandleFunc("POST /api/account/2fa/confirm", s.write(s.twoFactorConfirm))
	m.HandleFunc("POST /api/account/2fa/disable", s.write(s.twoFactorDisable))
	m.HandleFunc("GET /api/settings", s.admin(s.settings))
	m.HandleFunc("GET /api/updates", s.admin(s.listUpdates))
	m.HandleFunc("POST /api/deploy", s.admin(s.triggerDeploy))
	m.HandleFunc("GET /api/audit", s.admin(s.listAudit))

	m.HandleFunc("GET /api/posts", s.write(s.listPosts))
	m.HandleFunc("GET /api/tags", s.write(s.listTags))
	m.HandleFunc("PUT /api/tags/{tag}/label", s.admin(s.setTagLabel))
	m.HandleFunc("DELETE /api/tags/{tag}/label", s.admin(s.clearTagLabel))
	m.HandleFunc("POST /api/posts", s.write(s.createPost))
	m.HandleFunc("GET /api/posts/{slug}", s.write(s.getPost))
	m.HandleFunc("PUT /api/posts/{slug}", s.write(s.savePost))
	m.HandleFunc("DELETE /api/posts/{slug}", s.write(s.deletePost))
	m.HandleFunc("POST /api/posts/{slug}/duplicate", s.write(s.duplicatePost))
	m.HandleFunc("POST /api/posts/{slug}/{action}", s.write(s.postAction))
	m.HandleFunc("GET /api/posts/{slug}/markdown", s.write(s.getMarkdown))
	m.HandleFunc("PUT /api/posts/{slug}/markdown", s.write(s.putMarkdown))
	m.HandleFunc("GET /api/posts/{slug}/revisions", s.write(s.listRevisions))
	m.HandleFunc("GET /api/posts/{slug}/revisions/{version}", s.write(s.getRevision))
	m.HandleFunc("POST /api/posts/{slug}/revisions/{version}/restore", s.write(s.restoreRevision))
	m.HandleFunc("GET /api/posts/{slug}/redirects", s.write(s.listPostRedirects))
	m.HandleFunc("DELETE /api/posts/{slug}/redirects/{from}", s.write(s.deleteRedirect))
	m.HandleFunc("POST /api/preview", s.write(s.preview))
	m.HandleFunc("GET /api/media", s.write(s.listMedia))
	m.HandleFunc("POST /api/media", s.write(s.uploadMedia))
	m.HandleFunc("PATCH /api/media/{id}", s.write(s.updateMedia))
	m.HandleFunc("DELETE /api/media/{id}", s.write(adminOnly(s.deleteMedia)))
	m.HandleFunc("GET /api/export.tar.gz", s.reader(adminOnly(s.export)))
	m.HandleFunc("GET /api/content/posts", s.reader(s.contentList))
	m.HandleFunc("GET /api/content/posts/{slug}", s.reader(s.contentPost))
	m.HandleFunc("GET /api/content/posts/{slug}/html", s.reader(s.contentHTML))
	m.HandleFunc("GET /api/content/tags", s.reader(s.contentTags))
	for _, f := range feedFormats {
		m.HandleFunc("GET /api/content/"+f.file, s.reader(s.contentFeed(f)))
	}
	m.HandleFunc("GET /api/content/"+sitemapFile, s.reader(s.contentSitemap))
	m.HandleFunc("GET /api/content/redirects", s.reader(s.contentRedirects))
	m.HandleFunc("GET /api/backup.tar.gz", s.admin(s.backup))

	m.HandleFunc("GET "+mediaPrefix+"{name}", s.serveMedia)

	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		var allow []string
		probe := r.Clone(r.Context())
		for _, method := range []string{"DELETE", "GET", "HEAD", "PATCH", "POST", "PUT"} {
			probe.Method = method
			if _, pattern := m.Handler(probe); strings.HasPrefix(pattern, method+" ") || (method == "HEAD" && strings.HasPrefix(pattern, "GET ")) {
				allow = append(allow, method)
			}
		}
		if len(allow) > 0 {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			fail(w, http.StatusMethodNotAllowed, "method_not_allowed", "This endpoint does not accept that HTTP method.", "")
			return
		}
		fail(w, http.StatusNotFound, "not_found", "There is no such API endpoint.", "")
	})
	m.Handle("/", s.panel)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.Error("health check failed", "err", err)
		fail(w, http.StatusServiceUnavailable, "unavailable", "The database is not answering.", "")
		return
	}
	reply(w, http.StatusOK, map[string]string{"status": "ok", "version": s.cfg.Version})
}

// headers applies security headers everywhere; the panel adds its CSP.
func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		if s.origin.Scheme == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/healthz" {
			h.Set("Cache-Control", "no-store")
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("handler panic", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
				fail(w, http.StatusInternalServerError, "internal", "Something went wrong on the server. Your last change may not be saved.", "")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
