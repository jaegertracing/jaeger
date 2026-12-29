// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

// withCaps builds a provider that always reports caps.
func withCaps(caps BackendCapabilities) BackendCapabilityProvider {
	return func(*http.Request) BackendCapabilities { return caps }
}

func TestNotExistingUiConfig(t *testing.T) {
	handler, err := newStaticAssetsHandler(
		&QueryOptions{UIConfig: UIConfig{AssetsPath: "/foo/bar"}},
		noBackendCaps,
		zap.NewNop(),
	)
	require.ErrorContains(t, err, "no such file or directory")
	assert.Nil(t, handler)
}

func TestRegisterStaticHandlerPanic(t *testing.T) {
	logger, buf := testutils.NewLogger()
	assert.Panics(t, func() {
		closer := RegisterStaticHandler(
			http.NewServeMux(),
			logger,
			&QueryOptions{
				UIConfig: UIConfig{
					AssetsPath: "/foo/bar",
				},
			},
			noBackendCaps,
		)
		defer closer.Close()
	})
	assert.Contains(t, buf.String(), "Could not create static assets handler")
	assert.Contains(t, buf.String(), "no such file or directory")
}

func TestRegisterStaticHandler(t *testing.T) {
	testCases := []struct {
		basePath                    string // input to the test
		subroute                    bool   // should we create a subroute?
		baseURL                     string // expected URL prefix
		archiveStorage              bool   // archive storage enabled?
		metricsStorage              bool   // metrics storage enabled?
		logAccess                   bool
		UIConfigPath                string // path to UI config
		expectedUIConfig            string // expected UI config
		expectedBackendCapabilities string // expected backend capabilities blob
	}{
		{
			basePath:                    "",
			baseURL:                     "/",
			archiveStorage:              false,
			logAccess:                   true,
			UIConfigPath:                "",
			expectedUIConfig:            "JAEGER_CONFIG=DEFAULT_CONFIG;",
			expectedBackendCapabilities: `JAEGER_BACKEND_CAPABILITIES = {"archiveStorage":false,"metricsStorage":false,"searchWithoutServiceName":false,"aiAssistant":false};`,
		},
		{
			basePath:                    "/",
			baseURL:                     "/",
			archiveStorage:              false,
			UIConfigPath:                "fixture/ui-config.json",
			expectedUIConfig:            `JAEGER_CONFIG = {"x":"y"};`,
			expectedBackendCapabilities: `JAEGER_BACKEND_CAPABILITIES = {"archiveStorage":false,"metricsStorage":false,"searchWithoutServiceName":false,"aiAssistant":false};`,
		},
		{
			basePath:                    "/jaeger",
			baseURL:                     "/jaeger/",
			subroute:                    true,
			archiveStorage:              true,
			UIConfigPath:                "fixture/ui-config.js",
			expectedUIConfig:            "function UIConfig(){",
			expectedBackendCapabilities: `JAEGER_BACKEND_CAPABILITIES = {"archiveStorage":true,"metricsStorage":false,"searchWithoutServiceName":false,"aiAssistant":false};`,
		},
		{
			basePath:                    "/metrics",
			baseURL:                     "/metrics/",
			subroute:                    true,
			metricsStorage:              true,
			UIConfigPath:                "fixture/ui-config.js",
			expectedUIConfig:            "function UIConfig(){",
			expectedBackendCapabilities: `JAEGER_BACKEND_CAPABILITIES = {"archiveStorage":false,"metricsStorage":true,"searchWithoutServiceName":false,"aiAssistant":false};`,
		},
	}
	httpClient = &http.Client{
		Timeout: 2 * time.Second,
	}
	for _, testCase := range testCases {
		t.Run("basePath="+testCase.basePath, func(t *testing.T) {
			logger, logBuf := testutils.NewLogger()
			r := http.NewServeMux()
			closer := RegisterStaticHandler(
				r, logger, &QueryOptions{
					UIConfig: UIConfig{
						ConfigFile: testCase.UIConfigPath,
						AssetsPath: "fixture",
						LogAccess:  testCase.logAccess,
					},
					BasePath: testCase.basePath,
				},
				withCaps(BackendCapabilities{
					ArchiveStorage: testCase.archiveStorage,
					MetricsStorage: testCase.metricsStorage,
				}),
			)
			defer closer.Close()

			server := httptest.NewServer(r)
			defer server.Close()

			httpGet := func(path string) string {
				url := fmt.Sprintf("%s%s%s", server.URL, testCase.baseURL, path)
				resp, err := httpClient.Get(url)
				require.NoError(t, err)
				defer resp.Body.Close()

				respByteArray, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, resp.StatusCode, "url: %s, response: %v", url, string(respByteArray))
				return string(respByteArray)
			}

			html := httpGet("") // get home page
			assert.Contains(t, html, testCase.expectedUIConfig, "actual: %v", html)
			assert.Contains(t, html, testCase.expectedBackendCapabilities, "actual: %v", html)
			assert.Contains(t, html, `JAEGER_VERSION = {"gitCommit":"","gitVersion":"dev","buildDate":""};`, "actual: %v", html)
			// Verify the inline base-path script marker is present and the backend
			// did not rewrite <base href> to a path-specific value (ADR-009).
			assert.Contains(t, html, `data-inject-target="BASE_URL"`, "<base> tag must carry data-inject-target marker for client-side base-path detection")
			if testCase.basePath != "" && testCase.basePath != "/" {
				assert.NotContains(t, html, `<base href="`+testCase.baseURL+`"`, "backend must not inject path-specific <base href>")
			}

			asset := httpGet("static/asset.txt")
			assert.Contains(t, asset, "some asset", "actual: %v", asset)
			if testCase.logAccess {
				assert.Contains(t, logBuf.String(), "static/asset.txt")
			} else {
				assert.NotContains(t, logBuf.String(), "static/asset.txt")
			}
		})
	}
}

// TestStaticHandlerInjectsBackendCapabilities covers the handler's whole part in this:
// serialize what the provider reports into the JAEGER_BACKEND_CAPABILITIES slot, under the
// key names and in the order the UI bundle expects.
func TestStaticHandlerInjectsBackendCapabilities(t *testing.T) {
	tests := []struct {
		name string
		caps BackendCapabilities
	}{
		{
			name: "nothing supported",
			caps: BackendCapabilities{},
		},
		{
			name: "everything supported",
			caps: BackendCapabilities{
				ArchiveStorage:           true,
				MetricsStorage:           true,
				SearchWithoutServiceName: true,
				AIAssistant:              true,
			},
		},
		{
			name: "one flag does not imply another",
			caps: BackendCapabilities{SearchWithoutServiceName: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := http.NewServeMux()
			closer := RegisterStaticHandler(
				r, zap.NewNop(),
				&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture"}, BasePath: ""},
				withCaps(tt.caps),
			)
			defer closer.Close()

			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
			body := rr.Body.String()

			expected := fmt.Sprintf(
				`JAEGER_BACKEND_CAPABILITIES = {"archiveStorage":%t,"metricsStorage":%t,"searchWithoutServiceName":%t,"aiAssistant":%t};`,
				tt.caps.ArchiveStorage, tt.caps.MetricsStorage,
				tt.caps.SearchWithoutServiceName, tt.caps.AIAssistant,
			)
			assert.Contains(t, body, expected, "backend capabilities injection mismatch")
			assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"), "a per-caller page must not be served from a shared cache")
		})
	}
}

func TestPathDepth(t *testing.T) {
	tests := []struct {
		basePath    string
		requestPath string
		want        int
	}{
		{basePath: "", requestPath: "/", want: 0},
		{basePath: "", requestPath: "/search", want: 0},
		{basePath: "", requestPath: "/trace/abc", want: 1},
		{basePath: "", requestPath: "/trace/abc/", want: 2},
		{basePath: "/", requestPath: "/trace/abc", want: 1},
		{basePath: "/jaeger", requestPath: "/jaeger/", want: 0},
		{basePath: "/jaeger", requestPath: "/jaeger/search", want: 0},
		{basePath: "/jaeger", requestPath: "/jaeger/trace/abc", want: 1},
		// An escaped slash is not a path separator for the browser either.
		{basePath: "", requestPath: "/trace/ab%2Fcd", want: 1},
		{basePath: "/jaeger", requestPath: "/jaeger/trace/ab%2Fcd", want: 1},
		// The browser sends a non-ASCII prefix escaped; it is the configured prefix all the same.
		{basePath: "/café", requestPath: "/caf%C3%A9/", want: 0},
		{basePath: "/café", requestPath: "/caf%C3%A9/trace/abc", want: 1},
		{basePath: "/a b/jaeger", requestPath: "/a%20b/jaeger/trace/abc", want: 1},
		// An escaped slash in the prefix is part of one segment, so it does not match two.
		{basePath: "/a/b", requestPath: "/a%2Fb/trace/abc", want: 2},
		// A malformed escape does not match the prefix.
		{basePath: "/jaeger", requestPath: "/%zz/trace/abc", want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.basePath+tt.requestPath, func(t *testing.T) {
			assert.Equal(t, tt.want, pathDepth(tt.basePath, tt.requestPath))
		})
	}
}

func TestRelativeBaseHref(t *testing.T) {
	assert.Equal(t, "./", relativeBaseHref(0))
	assert.Equal(t, "../", relativeBaseHref(1))
	assert.Equal(t, "../../", relativeBaseHref(2))
}

// TestStaticHandlerPutsBaseFirstInHead checks that a deep link gets a <base> in
// the markup ahead of everything else in <head>, so that the browser's preload
// scanner resolves the relative asset URLs against the UI's mount point.
func TestStaticHandlerPutsBaseFirstInHead(t *testing.T) {
	tests := []struct {
		basePath string
		path     string
		want     string
	}{
		{basePath: "", path: "/", want: `<head><base href="./" />`},
		{basePath: "", path: "/trace/abc", want: `<head><base href="../" />`},
		{basePath: "/jaeger", path: "/jaeger/trace/abc", want: `<head><base href="../" />`},
		{basePath: "/café", path: "/caf%C3%A9/trace/abc", want: `<head><base href="../" />`},
		// An encoded slash is one segment to the browser, so serveSPA must count the
		// escaped path rather than r.URL.Path, where it is already a separator.
		{basePath: "", path: "/trace/ab%2Fcd", want: `<head><base href="../" />`},
		{basePath: "/jaeger", path: "/jaeger/trace/ab%2Fcd", want: `<head><base href="../" />`},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			r := http.NewServeMux()
			closer := RegisterStaticHandler(r, zap.NewNop(),
				&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture"}, BasePath: tt.basePath},
				withCaps(BackendCapabilities{}))
			defer closer.Close()

			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tt.path, http.NoBody))
			require.Equal(t, http.StatusOK, rr.Code)
			body := rr.Body.String()
			assert.Contains(t, body, tt.want)
			assert.Less(t, strings.Index(body, tt.want), strings.Index(body, `data-inject-target="BASE_URL"`),
				"the server's <base> must come before the one the UI adds")
		})
	}
}

// TestStaticHandlerAnswersMisresolvedAssetsWith404 checks that an asset URL resolved
// against a deep link, such as /trace/static/index.js, gets a 404 rather than
// index.html, while the pages around it are still served.
func TestStaticHandlerAnswersMisresolvedAssetsWith404(t *testing.T) {
	tests := []struct {
		basePath string
		path     string
		want     int
	}{
		{basePath: "", path: "/trace/static/index.js", want: http.StatusNotFound},
		{basePath: "", path: "/trace/abc/static/index.css", want: http.StatusNotFound},
		{basePath: "", path: "/trace/%73tatic/index.js", want: http.StatusNotFound},
		{basePath: "/jaeger", path: "/jaeger/trace/static/index.js", want: http.StatusNotFound},
		{basePath: "/café", path: "/caf%C3%A9/trace/static/index.js", want: http.StatusNotFound},
		{basePath: "", path: "/trace/abc", want: http.StatusOK},
		// A trace ID is the last segment, so one spelled static is still a page.
		{basePath: "", path: "/trace/static", want: http.StatusOK},
		{basePath: "", path: "/search", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.basePath+tt.path, func(t *testing.T) {
			r := http.NewServeMux()
			closer := RegisterStaticHandler(r, zap.NewNop(),
				&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture"}, BasePath: tt.basePath},
				withCaps(BackendCapabilities{}))
			defer closer.Close()

			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tt.path, http.NoBody))
			assert.Equal(t, tt.want, rr.Code)
			if tt.want == http.StatusNotFound {
				assert.NotContains(t, rr.Body.String(), "<html")
			}
		})
	}
}

func TestInsertBaseHrefWithoutHead(t *testing.T) {
	html := []byte("<html><body></body></html>")
	assert.Equal(t, html, insertBaseHref(html, "../"))
}

func TestStaticHandlerReflectsLatestAIHealthCheckPerRequest(t *testing.T) {
	var available atomic.Bool
	r := http.NewServeMux()
	closer := RegisterStaticHandler(
		r, zap.NewNop(),
		&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture"}, BasePath: ""},
		func(*http.Request) BackendCapabilities {
			return BackendCapabilities{AIAssistant: available.Load()}
		},
	)
	defer closer.Close()

	getBody := func() string {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
		return rr.Body.String()
	}

	require.Contains(t, getBody(), `"aiAssistant":false`)

	available.Store(true)
	require.Contains(t, getBody(), `"aiAssistant":true`,
		"next response must reflect the new AI health check value")

	available.Store(false)
	require.Contains(t, getBody(), `"aiAssistant":false`,
		"next response must reflect the new AI health check value")
}

// TestStaticHandlerReflectsSearchCapabilityPerRequest: a page loaded after the backend
// becomes reachable must offer "All Services" without a restart (RFC 0013 §3.6).
func TestStaticHandlerReflectsSearchCapabilityPerRequest(t *testing.T) {
	var supported atomic.Bool
	r := http.NewServeMux()
	closer := RegisterStaticHandler(
		r, zap.NewNop(),
		&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture"}, BasePath: ""},
		func(*http.Request) BackendCapabilities {
			return BackendCapabilities{SearchWithoutServiceName: supported.Load()}
		},
	)
	defer closer.Close()

	getBody := func() string {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
		return rr.Body.String()
	}

	require.Contains(t, getBody(), `"searchWithoutServiceName":false`)

	supported.Store(true)
	require.Contains(t, getBody(), `"searchWithoutServiceName":true`,
		"a backend that has since answered must be reflected without a restart")
}

func TestNewStaticAssetsHandlerErrors(t *testing.T) {
	_, err := newStaticAssetsHandler(
		&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture", ConfigFile: "fixture/invalid-config"}},
		noBackendCaps,
		zap.NewNop(),
	)
	require.Error(t, err)
}

func TestHotReloadUIConfig(t *testing.T) {
	// Shorten the reload TTL so the test doesn't have to wait the full default.
	prev := uiConfigReloadInterval
	uiConfigReloadInterval = 10 * time.Millisecond
	t.Cleanup(func() { uiConfigReloadInterval = prev })

	dir := t.TempDir()

	cfgFile, err := os.CreateTemp(dir, "*.json")
	require.NoError(t, err)
	defer cfgFile.Close()
	cfgFileName := cfgFile.Name()

	tmpFile, err := os.CreateTemp(dir, "*.json")
	require.NoError(t, err)
	defer tmpFile.Close()

	content, err := os.ReadFile("fixture/ui-config-hotreload.json")
	require.NoError(t, err)

	err = syncWrite(cfgFile, tmpFile, content)
	require.NoError(t, err)

	h, err := newStaticAssetsHandler(
		&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture", ConfigFile: cfgFileName}},
		noBackendCaps,
		zap.NewNop(),
	)
	require.NoError(t, err)
	defer h.Close()

	assert.Contains(t, string(h.deriveIndexHTML(httptest.NewRequest(http.MethodGet, "/", http.NoBody))), "About Jaeger")

	newContent := strings.Replace(string(content), "About Jaeger", "About a new Jaeger", 1)
	err = syncWrite(cfgFile, tmpFile, []byte(newContent))
	require.NoError(t, err)

	// The TTL on the cached UI config is 10ms; deriveIndexHTML re-reads from
	// disk after that. Poll until the new content is picked up.
	require.Eventually(t, func() bool {
		return strings.Contains(string(h.deriveIndexHTML(httptest.NewRequest(http.MethodGet, "/", http.NoBody))), "About a new Jaeger")
	}, time.Second, 5*time.Millisecond, "TTL-based reload did not pick up the new UI config content")
}

func TestUIConfigReloadErrorKeepsCachedValue(t *testing.T) {
	prev := uiConfigReloadInterval
	uiConfigReloadInterval = 10 * time.Millisecond
	t.Cleanup(func() { uiConfigReloadInterval = prev })

	dir := t.TempDir()
	cfgFile, err := os.CreateTemp(dir, "*.json")
	require.NoError(t, err)
	defer cfgFile.Close()
	cfgFileName := cfgFile.Name()

	tmpFile, err := os.CreateTemp(dir, "*.json")
	require.NoError(t, err)
	defer tmpFile.Close()

	good, err := os.ReadFile("fixture/ui-config-hotreload.json")
	require.NoError(t, err)
	require.NoError(t, syncWrite(cfgFile, tmpFile, good))

	zcore, logObserver := observer.New(zapcore.ErrorLevel)
	h, err := newStaticAssetsHandler(
		&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture", ConfigFile: cfgFileName}},
		noBackendCaps,
		zap.New(zcore),
	)
	require.NoError(t, err)
	defer h.Close()

	// Overwrite the file with content that fails to parse, then wait past
	// the TTL so the next deriveIndexHTML triggers a reload.
	require.NoError(t, syncWrite(cfgFile, tmpFile, []byte("{not valid json")))

	require.Eventually(t, func() bool {
		// Force a reload attempt by calling deriveIndexHTML; the malformed
		// file should produce a logged error while leaving the previously
		// cached "About Jaeger" content intact.
		body := string(h.deriveIndexHTML(httptest.NewRequest(http.MethodGet, "/", http.NoBody)))
		if !strings.Contains(body, "About Jaeger") {
			return false
		}
		return logObserver.FilterMessage("could not reload UI config; keeping previously cached value").Len() > 0
	}, time.Second, 5*time.Millisecond,
		"expected the static handler to keep the previously cached UI config when a reload fails")
}

func TestDeriveIndexHTMLInjectsUIConfigVerbatim(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		content  string
		expected string
	}{
		{
			name:     "json",
			fileName: "ui-config.json",
			content:  `{"menu":[{"label":"Grafana","url":"https://grafana.example.com/d/abc?var-service=$service&var-env=${env}&var-n=$1&cost=$$"}]}`,
			expected: `JAEGER_CONFIG = {"menu":[{"label":"Grafana","url":"https://grafana.example.com/d/abc?var-service=$service\u0026var-env=${env}\u0026var-n=$1\u0026cost=$$"}]};`,
		},
		{
			name:     "js",
			fileName: "ui-config.js",
			content:  "function UIConfig() {\n  return { url: '/d/abc?var-service=$service&var-env=${env}', price: '$5', cost: '$$' };\n}",
			expected: "function UIConfig() {\n  return { url: '/d/abc?var-service=$service&var-env=${env}', price: '$5', cost: '$$' };\n}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgFile := filepath.Join(t.TempDir(), tt.fileName)
			require.NoError(t, os.WriteFile(cfgFile, []byte(tt.content), 0o600))

			h, err := newStaticAssetsHandler(
				&QueryOptions{UIConfig: UIConfig{AssetsPath: "fixture", ConfigFile: cfgFile}},
				noBackendCaps,
				zap.NewNop(),
			)
			require.NoError(t, err)
			defer h.Close()

			html := string(h.deriveIndexHTML(httptest.NewRequest(http.MethodGet, "/", http.NoBody)))
			assert.Contains(t, html, tt.expected)
		})
	}
}

func TestLoadUIConfig(t *testing.T) {
	type testCase struct {
		configFile      string
		expected        *loadedConfig
		expectedError   string
		expectedContent string
	}

	readJSFixture := func(name string) []byte {
		content, err := os.ReadFile(name)
		require.NoError(t, err)
		return bytes.TrimSpace(content)
	}

	run := func(description string, testCase testCase) {
		t.Run(description, func(t *testing.T) {
			config, err := loadUIConfig(testCase.configFile)
			if testCase.expectedError != "" {
				require.EqualError(t, err, testCase.expectedError)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, testCase.expected, config)

			if testCase.expectedContent != "" {
				h, err := newStaticAssetsHandler(
					&QueryOptions{UIConfig: UIConfig{ConfigFile: testCase.configFile}},
					noBackendCaps,
					zap.NewNop(),
				)
				require.NoError(t, err)
				defer h.Close()
				assert.Contains(t, string(h.deriveIndexHTML(httptest.NewRequest(http.MethodGet, "/", http.NoBody))), testCase.expectedContent)
			}
		})
	}

	run("no config", testCase{})
	run("invalid json config", testCase{
		configFile:    "invalid",
		expectedError: "cannot read UI config file invalid: open invalid: no such file or directory",
	})
	run("unsupported type", testCase{
		configFile:    "fixture/ui-config.toml",
		expectedError: "unrecognized UI config file format, expecting .js or .json file: fixture/ui-config.toml",
	})
	run("malformed", testCase{
		configFile:    "fixture/ui-config-malformed.json",
		expectedError: "cannot parse UI config file fixture/ui-config-malformed.json: invalid character '=' after object key",
	})
	run("json", testCase{
		configFile: "fixture/ui-config.json",
		expected: &loadedConfig{
			config: []byte(`JAEGER_CONFIG = {"x":"y"};`),
			regexp: configPattern,
		},
	})
	c, _ := json.Marshal(map[string]any{
		"menu": []any{
			map[string]any{
				"label": "GitHub",
				"url":   "https://github.com/jaegertracing/jaeger",
			},
		},
	})
	run("json-menu", testCase{
		configFile: "fixture/ui-config-menu.json",
		expected: &loadedConfig{
			config: append([]byte("JAEGER_CONFIG = "), append(c, byte(';'))...),
			regexp: configPattern,
		},
	})
	run("malformed js config", testCase{
		configFile:    "fixture/ui-config-malformed.js",
		expectedError: "UI config file must define function UIConfig(): fixture/ui-config-malformed.js",
	})
	run("js", testCase{
		configFile: "fixture/ui-config.js",
		expected: &loadedConfig{
			regexp: configJsPattern,
			config: readJSFixture("fixture/ui-config.js"),
		},
		expectedContent: "function UIConfig()",
	})
	run("js-menu", testCase{
		configFile: "fixture/ui-config-menu.js",
		expected: &loadedConfig{
			regexp: configJsPattern,
			config: readJSFixture("fixture/ui-config-menu.js"),
		},
		expectedContent: "function UIConfig()",
	})
}

type fakeFile struct {
	os.File
}

func (*fakeFile) Read([]byte) (n int, err error) {
	return 0, errors.New("read error")
}

func TestLoadIndexHTMLReadError(t *testing.T) {
	open := func(string) (http.File, error) {
		return &fakeFile{}, nil
	}
	_, err := loadIndexHTML(open)
	require.Error(t, err)
}

// syncWrite ensures data is written to the given filename and flushed to disk.
// This ensures that any watchers looking for file system changes can be reliably alerted.
func syncWrite(target *os.File, temp *os.File, data []byte) error {
	f, err := os.OpenFile(temp.Name(), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_SYNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), target.Name())
}
