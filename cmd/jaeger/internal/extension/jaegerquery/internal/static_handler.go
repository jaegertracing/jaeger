// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/ui"
	"github.com/jaegertracing/jaeger/internal/version"
)

var (
	// The following patterns are searched and replaced in the index.html as a way of customizing the UI.
	configPattern       = regexp.MustCompile("JAEGER_CONFIG *= *DEFAULT_CONFIG;")
	configJsPattern     = regexp.MustCompile(`(?im)^\s*//\s*JAEGER_CONFIG_JS.*\n.*`)
	versionPattern      = regexp.MustCompile("JAEGER_VERSION *= *DEFAULT_VERSION;")
	capabilitiesPattern = regexp.MustCompile("JAEGER_BACKEND_CAPABILITIES *= *DEFAULT_BACKEND_CAPABILITIES;")
	// headTagPattern matches the opening <head> tag, after which serveSPA inserts a <base>.
	headTagPattern = regexp.MustCompile(`(?i)<head(\s[^>]*)?>`)
)

// uiConfigReloadInterval is the TTL on the cached UI config: deriveIndexHTML
// re-reads the file from disk when the cached value is older than this. A
// package-level var (not const) so tests can shorten it. Matches the
// "load from disk on demand, cache for N" pattern used by configtls'
// certificate reloader — no background goroutine needed.
var uiConfigReloadInterval = 10 * time.Second

// BackendCapabilities is the JSON shape injected into index.html via the
// JAEGER_BACKEND_CAPABILITIES search-replace pattern. It tells the UI which surfaces to
// offer: the archive and metrics screens, the "All Services" search option (RFC 0013),
// and the AI chat panel.
type BackendCapabilities struct {
	ArchiveStorage           bool `json:"archiveStorage"`
	MetricsStorage           bool `json:"metricsStorage"`
	SearchWithoutServiceName bool `json:"searchWithoutServiceName"`
	AIAssistant              bool `json:"aiAssistant"`
}

// BackendCapabilityProvider reports what the deployment can currently do for the caller of
// the page request. It is called on every SPA serve rather than evaluated once at startup,
// because not every flag is settled by then: the AI sidecar's reachability changes while the
// process runs, a storage backend that answers for itself may not have been reachable when
// jaeger-query started, and the AI panel is offered only to a caller the ai.auth extension
// admits. Flags that do follow from configuration are simply constant within a provider.
type BackendCapabilityProvider func(*http.Request) BackendCapabilities

// RegisterStaticHandler builds and registers the static-assets handler on r.
func RegisterStaticHandler(
	r *http.ServeMux,
	logger *zap.Logger,
	qOpts *QueryOptions,
	backendCaps BackendCapabilityProvider,
) io.Closer {
	h, err := newStaticAssetsHandler(qOpts, backendCaps, logger)
	if err != nil {
		logger.Panic("Could not create static assets handler", zap.Error(err))
	}
	h.registerRoutes(r)
	return h
}

// staticAssetsHandler serves the Jaeger UI bundle. index.html is derived on
// every SPA serve, so every injected value is current. The raw bytes are
// cached; the UI config is cached with a TTL and re-read from disk on demand.
type staticAssetsHandler struct {
	assetsFS    http.FileSystem
	basePath    string
	logAccess   bool
	backendCaps BackendCapabilityProvider
	logger      *zap.Logger

	indexHTMLRaw []byte // read once from disk at boot
	uiConfigFile string // immutable after construction

	// uiConfig cache. Loaded once at boot for fail-fast validation, then
	// re-read lazily by deriveIndexHTML when uiConfigExpiry has passed.
	uiConfigMu     sync.RWMutex
	uiConfig       *loadedConfig // nil when uiConfigFile == ""
	uiConfigExpiry time.Time
}

type loadedConfig struct {
	regexp *regexp.Regexp
	config []byte
}

func newStaticAssetsHandler(
	qOpts *QueryOptions,
	backendCaps BackendCapabilityProvider,
	logger *zap.Logger,
) (*staticAssetsHandler, error) {
	assetsFS := ui.GetStaticFiles(logger)
	if qOpts.UIConfig.AssetsPath != "" {
		var err error
		assetsFS, err = openAssetsFS(qOpts.UIConfig.AssetsPath, logger)
		if err != nil {
			return nil, err
		}
	}
	raw, err := loadIndexHTML(assetsFS.Open)
	if err != nil {
		return nil, fmt.Errorf("cannot load index.html: %w", err)
	}
	h := &staticAssetsHandler{
		assetsFS:     assetsFS,
		basePath:     qOpts.BasePath,
		logAccess:    qOpts.UIConfig.LogAccess,
		backendCaps:  backendCaps,
		logger:       logger,
		indexHTMLRaw: raw,
		uiConfigFile: qOpts.UIConfig.ConfigFile,
	}
	if h.uiConfigFile != "" {
		// Eager initial load: surface UI-config syntax errors at startup
		// rather than letting them appear on the first page-load several
		// seconds later. Subsequent reloads are lazy, gated by uiConfigExpiry.
		cfg, err := loadUIConfig(h.uiConfigFile)
		if err != nil {
			return nil, err
		}
		h.uiConfig = cfg
		h.uiConfigExpiry = time.Now().Add(uiConfigReloadInterval)
		logger.Info("Using UI configuration", zap.String("path", h.uiConfigFile))
	}
	return h, nil
}

// getUIConfig returns the cached parsed UI config, re-reading it from disk
// when the TTL has elapsed. A reload error is logged and the previously
// cached value is kept — a transient I/O failure should not break the
// serve path. Returns nil when no UI config file is configured.
func (h *staticAssetsHandler) getUIConfig() *loadedConfig {
	if h.uiConfigFile == "" {
		return nil
	}
	now := time.Now()
	h.uiConfigMu.RLock()
	if now.Before(h.uiConfigExpiry) {
		cfg := h.uiConfig
		h.uiConfigMu.RUnlock()
		return cfg
	}
	h.uiConfigMu.RUnlock()

	h.uiConfigMu.Lock()
	defer h.uiConfigMu.Unlock()
	// We don't double-check uiConfigExpiry after taking the write lock; the
	// rare cost of a concurrent goroutine doing a redundant disk read for the
	// SPA root is well under what a useful test would have to fabricate. This
	// matches the configtls certReloader pattern.
	cfg, err := loadUIConfig(h.uiConfigFile)
	if err != nil {
		h.logger.Error("could not reload UI config; keeping previously cached value",
			zap.String("filename", h.uiConfigFile), zap.Error(err))
	} else {
		h.uiConfig = cfg
	}
	h.uiConfigExpiry = now.Add(uiConfigReloadInterval)
	return h.uiConfig
}

// deriveIndexHTML builds the served index.html from the cached raw bytes by
// applying every substitution on the spot — UI config, version, backend
// capabilities. Called per request so values that can change at runtime are
// always current.
//
// The <base href> is not injected here, since it depends on the request path;
// serveSPA adds it (see ADR-009).
func (h *staticAssetsHandler) deriveIndexHTML(r *http.Request) []byte {
	out := h.indexHTMLRaw
	if cfg := h.getUIConfig(); cfg != nil {
		out = cfg.regexp.ReplaceAllLiteral(out, cfg.config)
	}
	versionJSON, _ := json.Marshal(version.Get())
	out = versionPattern.ReplaceAllLiteral(out, fmt.Appendf(nil, "JAEGER_VERSION = %s;", versionJSON))
	capsJSON, _ := json.Marshal(h.backendCaps(r))
	out = capabilitiesPattern.ReplaceAllLiteral(out, fmt.Appendf(nil, "JAEGER_BACKEND_CAPABILITIES = %s;", capsJSON))
	return out
}

func loadIndexHTML(open func(string) (http.File, error)) ([]byte, error) {
	indexFile, err := open("/index.html")
	if err != nil {
		return nil, fmt.Errorf("cannot open index.html: %w", err)
	}
	defer indexFile.Close()
	indexBytes, err := io.ReadAll(indexFile)
	if err != nil {
		return nil, fmt.Errorf("cannot read from index.html: %w", err)
	}
	return indexBytes, nil
}

func loadUIConfig(uiConfig string) (*loadedConfig, error) {
	if uiConfig == "" {
		return nil, nil
	}
	bytesConfig, err := os.ReadFile(filepath.Clean(uiConfig))
	if err != nil {
		return nil, fmt.Errorf("cannot read UI config file %v: %w", uiConfig, err)
	}
	var r []byte

	ext := filepath.Ext(uiConfig)
	switch strings.ToLower(ext) {
	case ".json":
		var c map[string]any

		if err := json.Unmarshal(bytesConfig, &c); err != nil {
			return nil, fmt.Errorf("cannot parse UI config file %v: %w", uiConfig, err)
		}
		r, _ = json.Marshal(c)

		return &loadedConfig{
			regexp: configPattern,
			config: append([]byte("JAEGER_CONFIG = "), append(r, byte(';'))...),
		}, nil
	case ".js":
		r = bytes.TrimSpace(bytesConfig)
		re := regexp.MustCompile(`function\s+UIConfig(\s)?\(\s?\)(\s)?{`)
		if !re.Match(r) {
			return nil, fmt.Errorf("UI config file must define function UIConfig(): %v", uiConfig)
		}

		return &loadedConfig{
			regexp: configJsPattern,
			config: r,
		}, nil
	default:
		return nil, fmt.Errorf("unrecognized UI config file format, expecting .js or .json file: %v", uiConfig)
	}
}

func (h *staticAssetsHandler) loggingHandler(handler http.Handler) http.Handler {
	if !h.logAccess {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.logger.Info("serving static asset", zap.Stringer("url", r.URL))
		handler.ServeHTTP(w, r)
	})
}

func (h *staticAssetsHandler) registerRoutes(router *http.ServeMux) {
	basePath := h.basePath
	if basePath == "" {
		basePath = "/"
	}

	fileServer := http.FileServer(h.assetsFS)
	if basePath != "/" {
		fileServer = http.StripPrefix(basePath+"/", fileServer)
	}

	// Register static files handler
	var staticPattern string
	if basePath == "/" {
		staticPattern = "/static/"
	} else {
		staticPattern = basePath + "/static/"
	}
	router.Handle(staticPattern, h.loggingHandler(fileServer))

	// Register catch-all handler for SPA routing (serves index.html for all non-API routes).
	// This must be registered last to act as a fallback.
	// Note that the invalid /api/* routes return 404 directly.
	var catchAllPattern string
	if basePath == "/" {
		catchAllPattern = "/"
	} else {
		catchAllPattern = basePath + "/"
	}
	router.Handle(catchAllPattern, h.loggingHandler(http.HandlerFunc(h.serveSPA)))
}

func (h *staticAssetsHandler) serveSPA(w http.ResponseWriter, r *http.Request) {
	segments := segmentsBelowMount(h.basePath, r.URL.EscapedPath())
	// The UI's pages never sit under a static directory below the mount point, so a
	// request there is an asset URL resolved against the wrong base, such as
	// /trace/static/index.js. Answering it with index.html would only hide the mistake.
	if isUnderStaticDir(segments) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The page carries capabilities decided for this caller, so a shared cache must
	// not hand one caller's page to another. The assets under /static stay cacheable.
	w.Header().Set("Cache-Control", "no-store")
	depth := max(len(segments)-1, 0)
	//nolint:gosec // G705: only a count of path segments is taken from the request; the href is made of "./" and "../"
	_, _ = w.Write(insertBaseHref(h.deriveIndexHTML(r), relativeBaseHref(depth)))
}

// segmentsBelowMount splits escapedPath into the path segments below the UI's mount
// point. The mount point is removed one segment at a time, comparing each request
// segment unescaped with the configured basePath, so that a prefix such as /café
// matches the /caf%C3%A9 a browser sends. The segments that remain stay escaped, so
// an encoded slash (%2F) inside one does not split it.
func segmentsBelowMount(basePath, escapedPath string) []string {
	segments := strings.Split(strings.TrimPrefix(escapedPath, "/"), "/")
	for _, want := range strings.Split(strings.Trim(basePath, "/"), "/") {
		if want == "" || len(segments) == 0 {
			break
		}
		got, err := url.PathUnescape(segments[0])
		if err != nil || got != want {
			break
		}
		segments = segments[1:]
	}
	return segments
}

// pathDepth returns how many directories below the UI's mount point the document at
// escapedPath is, e.g. 1 for /trace/{id}.
func pathDepth(basePath, escapedPath string) int {
	return max(len(segmentsBelowMount(basePath, escapedPath))-1, 0)
}

// isUnderStaticDir reports whether a directory among segments, below the mount
// point and above the last segment, is named static.
func isUnderStaticDir(segments []string) bool {
	for _, segment := range segments[:max(len(segments)-1, 0)] {
		if name, err := url.PathUnescape(segment); err == nil && name == "static" {
			return true
		}
	}
	return false
}

// relativeBaseHref returns the UI's mount point as a URL relative to a document
// depth directories below it, e.g. "../" for /trace/{id}. Being relative, it
// resolves correctly behind a proxy that adds a prefix this server never sees.
func relativeBaseHref(depth int) string {
	if depth == 0 {
		return "./"
	}
	return strings.Repeat("../", depth)
}

// insertBaseHref inserts <base href> right after the opening <head> tag. The
// UI's inline script also adds a <base>, but only once it runs, which is after
// the browser's preload scanner has already resolved the relative asset URLs
// in <head> against the document URL. A <base> present in the markup is seen
// by the scanner, and being first it is also the one the UI reads.
func insertBaseHref(html []byte, href string) []byte {
	loc := headTagPattern.FindIndex(html)
	if loc == nil {
		return html
	}
	tag := `<base href="` + href + `" />`
	out := make([]byte, 0, len(html)+len(tag))
	out = append(out, html[:loc[1]]...)
	out = append(out, tag...)
	return append(out, html[loc[1]:]...)
}

// Close is a no-op; the handler holds no resources that need explicit
// teardown. Kept so the type continues to satisfy io.Closer for callers
// that wire it into a chain alongside other closeable handlers.
func (*staticAssetsHandler) Close() error { return nil }
