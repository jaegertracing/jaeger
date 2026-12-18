// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configopaque"
	"go.opentelemetry.io/collector/config/configoptional"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools"
)

// Defaults for Config fields. Applied when the field is left at its zero
// value (or, for AgentURL, when DefaultQueryOptions seeds the configoptional
// default).
const (
	DefaultAgentURL                  = "ws://localhost:16688"
	DefaultMaxRequestBodySize  int64 = 1 << 20 // 1 MiB
	DefaultHealthCheckInterval       = 30 * time.Second
	DefaultHealthCheckTimeout        = 2 * time.Second
)

// Config is the ai block of the query extension configuration. All defaults are seeded
// by the query extension's defaults via configoptional.Default, and a user's partial
// YAML block overlays only the fields they specify (configoptional unmarshals
// onto the seeded value), so unset fields keep their default. Validate is
// therefore a pure check — it does not mutate the receiver.
type Config struct {
	// Auth names an authenticator extension that guards the AI surfaces and
	// nothing else on the query port: the chat endpoint, the shared MCP endpoint,
	// and the aiAssistant flag that tells the UI to show the chat panel. The
	// server-wide http.auth setting applies to every route, which is the wrong
	// grain when the UI stays open while the AI features are rolled out to a
	// group. The extension also runs on every UI page load, so an anonymous
	// visitor shows up in it as one rejected attempt per page.
	Auth configoptional.Optional[confighttp.AuthConfig] `mapstructure:"auth"`
	// AgentURL is the WebSocket endpoint of an ACP-compatible agent sidecar.
	// For example, ws://localhost:16688
	// See https://agentclientprotocol.com/
	// Optional: leave empty (and set the mcp block) to expose the telemetry MCP
	// endpoint without the AI chat surface.
	AgentURL string `mapstructure:"agent_url" valid:"optional"`
	// AgentHeaders are extra HTTP headers sent on the agent WebSocket
	// handshake, for agents that require authentication. The header name is the
	// agent's choice, not ours (Goose expects "X-Secret-Key", others expect
	// "Authorization"), so this is a map rather than a token field: a new scheme
	// needs configuration instead of code.
	//
	// The values are configopaque.String, the collector's own secret-safe type,
	// so a credential stays out of logs and config dumps by construction rather
	// than by everyone remembering not to print it. Prefer env expansion
	// (${env:VAR}) over inline values. Ignored unless AgentURL is set.
	AgentHeaders configopaque.MapList `mapstructure:"agent_headers" valid:"optional"`
	// MCP exposes Jaeger telemetry MCP server at <basePath>/api/ai/mcp/ on
	// the query port. Present enables it, absent disables it — an empty block
	// (`mcp: {}`) is enough. It replaces the retired standalone jaeger_mcp
	// extension (which served :16687); point Cursor/IDE MCP clients at the query
	// port instead. Independent of AgentURL.
	MCP configoptional.Optional[MCPConfig] `mapstructure:"mcp"`
	// SessionReuse lets a chat conversation keep its ACP session between turns
	// instead of starting a fresh session on every turn. Off by default: with it
	// off, each turn is a new session and the earlier turns are replayed to the
	// agent as prompt blocks, which also works with an agent that cannot resume.
	//
	// Turning it on is not enough on its own. The gateway reuses a session only for
	// a caller whose identity it can derive from a header_forwarding capture, which
	// is the one source here that names a principal. ai.auth alone does not count:
	// it admits a request without naming who sent it. The propagated bearer token
	// does not count either, because its hash follows the credential rather than the
	// principal. A captured header is an identity only when a proxy in front of the
	// query server sets it and strips any copy the client sent; the gateway cannot
	// verify that, so reuse is an opt-in the operator makes by configuring both
	// header_forwarding and this field. Without a derived identity every turn is a
	// fresh session with replay, exactly as when this field is off.
	SessionReuse bool `mapstructure:"session_reuse" valid:"optional"`
	// MaxRequestBodySize limits the chat-handler request body. Must be positive.
	MaxRequestBodySize int64 `mapstructure:"max_request_body_size" valid:"optional"`
	// HealthCheckInterval controls how often the AI health checker contacts
	// the sidecar to determine if the chat surface should be advertised to
	// the UI. Set to 0 to disable the health checker (advertised capability
	// stays at false); negative values are rejected.
	HealthCheckInterval time.Duration `mapstructure:"health_check_interval" valid:"optional"`
	// HealthCheckTimeout is the per-check timeout. Must be positive when
	// HealthCheckInterval > 0; ignored when the checker is disabled.
	HealthCheckTimeout time.Duration `mapstructure:"health_check_timeout" valid:"optional"`
}

// MCPConfig configures the telemetry MCP endpoint. Its presence on Config is
// what enables the endpoint, so both fields are optional and an empty block is
// the common case.
type MCPConfig struct {
	// BaseURL is the externally-reachable scheme+authority a sidecar uses to
	// dial the turn-scoped MCP endpoint, e.g. "https://jaeger.example.com:16686".
	// The gateway announces "<BaseURL><basePath>/api/ai/mcp/<mcpRouteID>/" to
	// the sidecar in the session/new request.
	//
	// Optional override. If left empty, the gateway infers its own loopback address
	// when the sidecar is co-located (AgentURL is a loopback address), the query
	// server is bound to loopback or a wildcard, and TLS is off — the common
	// single-host deployment, which then needs no configuration at all (see
	// ResolveMCPBaseURL). Set this whenever the sidecar reaches the gateway at
	// some other address — behind a proxy, in another network namespace, with TLS
	// terminated elsewhere, or forwarded into a container — none of which the
	// query server can infer. Ignored unless AgentURL is also set.
	BaseURL string `mapstructure:"base_url" valid:"optional"`
	// SkillsDir is a directory of operator-supplied skill playbooks on the query
	// server's disk, served by the read_skill MCP tool under custom/ beside the
	// built-in skills, so an installation can add its own without rebuilding
	// Jaeger. Empty (the default) serves the built-in skills only.
	SkillsDir string `mapstructure:"skills_dir" valid:"optional"`
	// StreamableHTTP holds the options of the MCP Streamable HTTP transport the
	// endpoint is served over; see mcptools.StreamableHTTPConfig for each one.
	// None of them changes what the tools do.
	StreamableHTTP mcptools.StreamableHTTPConfig `mapstructure:"streamable_http" valid:"optional"`
	// ServerName is the name the MCP server advertises to clients. Empty (the
	// default) is "jaeger".
	ServerName string `mapstructure:"server_name" valid:"optional"`
	// MaxSpanDetailsPerRequest bounds how many spans one get_span_details,
	// get_trace_errors, or get_trace_topology call may request. Zero (the
	// default) is 20. Raised to at most 100.
	MaxSpanDetailsPerRequest int `mapstructure:"max_span_details_per_request" valid:"optional"`
	// MaxSearchResults bounds how much one search may return: the number of
	// traces find_traces searches, and the number of spans find_spans returns.
	// Zero (the default) is 100. Raised to at most 1000.
	//
	// Deliberately an int, not the uint32 the MCP handlers take: mapstructure
	// narrows into uint32 without an overflow check, so 2^32 would decode to 0
	// and quietly keep the default, and 2^32+1 would decode to 1 and pass
	// Validate. Validate range-checks this wider type and applyTo converts.
	MaxSearchResults int `mapstructure:"max_search_results" valid:"optional"`
	// MaxReadFileSize bounds how many bytes read_skill serves from one skill
	// file. Zero (the default) is 512 KiB. Raised to at most 10 MiB.
	MaxReadFileSize int64 `mapstructure:"max_read_file_size" valid:"optional"`
}

// applyTo overlays the operator's tunables onto the defaults, so a field left
// unset keeps the behaviour the retired jaeger_mcp extension had rather than
// silently dropping to a zero value — a zero limit would make the matching
// tool refuse every call.
func (c *MCPConfig) applyTo(cfg *mcptools.ServerParams) {
	if c.ServerName != "" {
		cfg.ServerName = c.ServerName
	}
	if c.MaxSpanDetailsPerRequest != 0 {
		cfg.MaxSpanDetailsPerRequest = c.MaxSpanDetailsPerRequest
	}
	if c.MaxSearchResults != 0 {
		// Validate has already range-checked this value, so the conversion is
		// lossless; the field is an int only so a wrapped value cannot slip past it.
		cfg.MaxSearchResults = uint32(c.MaxSearchResults) //nolint:gosec // G115: Validate caps the value at MaxSearchResultsLimit
	}
	if c.MaxReadFileSize != 0 {
		cfg.MaxReadFileSize = c.MaxReadFileSize
	}
}

func (c *MCPConfig) Validate() error {
	// Zero means "use the default", so only a set value is range-checked. A
	// negative or oversized value would otherwise be accepted at config load
	// and then either disable the tool or let one call allocate without limit.
	if c.MaxSpanDetailsPerRequest < 0 || c.MaxSpanDetailsPerRequest > mcptools.MaxSpanDetailsPerRequestLimit {
		return fmt.Errorf("ai.mcp.max_span_details_per_request must be between 1 and %d, or 0 to keep the default of %d",
			mcptools.MaxSpanDetailsPerRequestLimit, mcptools.DefaultMaxSpanDetailsPerRequest)
	}
	if c.MaxSearchResults < 0 || c.MaxSearchResults > mcptools.MaxSearchResultsLimit {
		return fmt.Errorf("ai.mcp.max_search_results must be between 1 and %d, or 0 to keep the default of %d",
			mcptools.MaxSearchResultsLimit, mcptools.DefaultMaxSearchResults)
	}
	if c.MaxReadFileSize < 0 || c.MaxReadFileSize > mcptools.MaxReadFileSizeLimit {
		return fmt.Errorf("ai.mcp.max_read_file_size must be between 1 and %d, or 0 to keep the default of %d",
			mcptools.MaxReadFileSizeLimit, mcptools.DefaultMaxReadFileSize)
	}
	if c.BaseURL == "" {
		return nil
	}
	// Reject anything we cannot turn into a dialable absolute URL. A relative
	// or scheme-less value would be announced verbatim and fail at the
	// sidecar, which is exactly the mid-turn failure this field exists to
	// avoid — so fail fast at config load instead.
	u, err := url.Parse(c.BaseURL)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return errors.New("ai.mcp.base_url must be an absolute URL including scheme and host, e.g. https://jaeger.example.com:16686")
	}
	return nil
}

// Validate is a pure check; defaults are supplied by DefaultQueryOptions
// (see the Config type-level comment) so by the time Validate runs the
// caller's struct already has sensible values for any field they omitted.
func (c *Config) Validate() error {
	if c.AgentURL == "" && !c.MCP.HasValue() {
		return errors.New("ai requires agent_url (AI chat) or mcp (telemetry MCP tools)")
	}
	if c.MaxRequestBodySize <= 0 {
		return errors.New("ai.max_request_body_size must be a positive integer")
	}
	if auth := c.Auth.Get(); auth != nil && auth.Config.AuthenticatorID == (component.ID{}) {
		return errors.New("ai.auth.authenticator must name an extension")
	}
	if c.HealthCheckInterval < 0 {
		return errors.New("ai.health_check_interval must not be negative (0 disables the health checker)")
	}
	if c.HealthCheckInterval > 0 && c.HealthCheckTimeout <= 0 {
		return errors.New("ai.health_check_timeout must be positive when health_check_interval is positive")
	}
	// MapList permits repeated names on the wire; a duplicated header would
	// silently keep only one value, so reject it here rather than guess which.
	if err := c.AgentHeaders.Validate(); err != nil {
		return fmt.Errorf("ai.agent_headers: %w", err)
	}
	// MCPConfig.Validate is reached by the collector's config walk on its own,
	// the same way OTLPProxyConfig's is; delegating to it here would only
	// duplicate the check and drop the "mcp:" path segment from the message.
	return nil
}

// ResolveMCPBaseURL returns the base URL the gateway announces for the turn-scoped
// MCP endpoint, or "" to announce no HTTP transport. An explicit base_url always
// wins. Otherwise the gateway infers its own loopback address, which requires every
// leg of the round trip to hold:
//
//   - The sidecar must be co-located: AgentURL is a loopback address, so the
//     sidecar shares this network namespace and its "localhost" is ours.
//   - The query server must actually be listening on loopback: a wildcard bind
//     (":16686", "0.0.0.0", "::") or a loopback bind. Bound to one specific
//     interface, say "10.0.0.5:16686", nothing answers on loopback.
//   - TLS must be off. A server certificate carries a SAN for the name operators
//     dial the gateway by, essentially never for an inferred loopback host, so an
//     inferred https:// URL fails certificate verification at the sidecar.
//
// If any leg is unmet, nothing is announced until an operator sets base_url. The
// gateway declines rather than guessing: a specific-interface bind or TLS is positive
// evidence that an inferred loopback URL is wrong, and there is nothing else here to
// derive a correct one from.
//
// One case this cannot detect: loopback forwarded across namespaces (a sidecar in a
// container published with "-p 127.0.0.1:16688:16688", or "kubectl port-forward").
// The gateway reaches the sidecar over loopback, but the sidecar's loopback is its
// own namespace, where the gateway is not listening. That is indistinguishable from
// genuine co-location here, and needs an explicit base_url.
//
// httpEndpoint is the query server's own HTTP host:port and tlsEnabled its own TLS
// setting; neither is derived from AgentURL, which only gates the inference.
func (c *Config) ResolveMCPBaseURL(ctx context.Context, httpEndpoint string, tlsEnabled bool) string {
	mcp := c.MCP.Get()
	if mcp == nil {
		return "" // MCP is off, so there is no endpoint to announce
	}
	if mcp.BaseURL != "" {
		return mcp.BaseURL
	}
	if tlsEnabled {
		return ""
	}
	if !isLoopbackURL(ctx, c.AgentURL) {
		return ""
	}
	boundHost, port, err := net.SplitHostPort(httpEndpoint)
	if err != nil || port == "" || port == "0" {
		// No fixed port to advertise (unset, or a dynamic ":0" resolved only at
		// listen time), so we cannot build a dialable URL — announce nothing.
		return ""
	}
	host := loopbackAnnounceHost(ctx, boundHost)
	if host == "" {
		return ""
	}
	// JoinHostPort, not concatenation: an IPv6 host has to be bracketed, or
	// "http://::1:16686" is not a parseable URL.
	return "http://" + net.JoinHostPort(host, port)
}

// loopbackAnnounceHost returns the host to announce for the query server's bound
// host, or "" when the gateway is not reachable over loopback. A wildcard bind
// listens on every interface including loopback, so "localhost" is announced. A
// loopback bind is announced verbatim rather than as "localhost", because on a
// dual-stack host "localhost" may resolve to the family the gateway did not bind
// (127.0.0.1 against a "[::1]" bind, or the reverse).
func loopbackAnnounceHost(ctx context.Context, boundHost string) string {
	if boundHost == "" {
		return "localhost" // ":16686" — wildcard, every interface
	}
	ip := hostIP(ctx, boundHost)
	switch {
	case ip == nil:
		return "" // not resolvable, so not something we can reason about
	case ip.IsUnspecified():
		return "localhost" // "0.0.0.0" / "::" — wildcard
	case ip.IsLoopback():
		return boundHost
	default:
		return "" // one specific non-loopback interface
	}
}

// isLoopbackURL reports whether rawURL's host is a loopback address. Used to detect
// a co-located sidecar from AgentURL.
func isLoopbackURL(ctx context.Context, rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	ip := hostIP(ctx, u.Hostname())
	return ip != nil && ip.IsLoopback()
}

// hostLookupTimeout bounds name resolution in hostIP on top of whatever deadline
// the caller's context carries. The resolver is consulted while the query server is
// starting up, so an unreachable or slow DNS server must not stall startup; giving
// up means "not loopback", which only declines to infer.
const hostLookupTimeout = 2 * time.Second

// lookupIPAddr is net.DefaultResolver's lookup, indirected so tests can exercise the
// name-resolution path without depending on what DNS or /etc/hosts happens to answer
// in the environment the tests run in.
var lookupIPAddr = net.DefaultResolver.LookupIPAddr

// hostIP resolves a host — a name or an IP literal — to an IP address, or nil if it
// does not resolve. Resolving, rather than string-matching "localhost", is what
// makes the loopback checks agree with what a dial would actually do: it accepts
// any spelling of a name that maps to loopback, "LOCALHOST" or an /etc/hosts alias
// included, instead of the one spelling a comparison would hard-code.
func hostIP(ctx context.Context, host string) net.IP {
	if host == "" {
		return nil
	}
	// An IP literal needs no resolver at all, which keeps the common case off the
	// network entirely. netip.ParseAddr rather than net.ParseIP so that an IPv6
	// zone, "::1%lo0", parses instead of being rejected.
	if addr, err := netip.ParseAddr(host); err == nil {
		return net.IP(addr.AsSlice())
	}
	// "localhost" is the one name worth short-circuiting: it is the host in
	// DefaultAgentURL, so resolving it would put a lookup on every default-config
	// startup to learn what every resolver on every platform already agrees on. Any
	// other name still goes to the resolver below.
	if strings.EqualFold(host, "localhost") {
		// A fresh value, not net.IPv6loopback: that is a mutable package var, and
		// callers have no reason to be handed an alias of it.
		return net.IPv4(127, 0, 0, 1)
	}
	ctx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()
	addrs, err := lookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil
	}
	return addrs[0].IP
}
