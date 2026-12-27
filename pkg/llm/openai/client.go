package openai

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/llm/internal/retryafter"
	"github.com/sashabaranov/go-openai"
)

// clientConfig carries the transport settings every client in this package
// shares: which endpoint to talk to and what headers to add.
type clientConfig struct {
	baseURL string
	headers map[string]string
	// detectCut makes a stream without its terminator fail (see streamDoer).
	// Only Provider sets it: its reader accepts a finish reason instead.
	detectCut bool
}

// Option configures a chat Provider. Both the sampling options
// (WithTemperature, WithTopP, WithSeed) and the transport options
// (WithBaseURL, WithHTTPHeader) satisfy it, so one call can mix them.
type Option interface{ applyProvider(*Provider) }

// ClientOption configures transport for any client in this package —
// Provider, Embedder, VisionAnalyzer, SummaryProvider.
//
// It is a strict subset of Option. Sampling has no meaning for an
// embedder, so NewEmbedder and friends accept only these: passing
// WithTemperature to one is a compile error rather than an option that
// silently does nothing.
type ClientOption interface {
	Option
	applyClient(*clientConfig)
}

// providerOptionFunc adapts a plain func to Option, for settings that
// exist only on a chat Provider.
type providerOptionFunc func(*Provider)

func (f providerOptionFunc) applyProvider(p *Provider) { f(p) }

// clientOptionFunc adapts a plain func to ClientOption. applyProvider
// routes through the Provider's embedded clientConfig, which is what
// lets a single transport option work on every constructor.
type clientOptionFunc func(*clientConfig)

func (f clientOptionFunc) applyClient(c *clientConfig) { f(c) }
func (f clientOptionFunc) applyProvider(p *Provider)   { f(&p.cfg) }

// WithBaseURL points the client at an OpenAI-compatible endpoint —
// OpenRouter, Ollama, vLLM, Groq, Together, or any gateway speaking the
// same API.
//
// This is the only way to keep an Embedder, VisionAnalyzer, or
// SummaryProvider off api.openai.com. Without it they call OpenAI
// directly, which on a deliberately local or gateway-only deployment
// means an unexpected egress and a key the operator may not hold.
//
// OPENAI_API_KEY is read only for OpenAI's own API. For any other endpoint
// pass its key explicitly, or "" when it needs none.
//
// url must be absolute, HTTP(S), and free of embedded credentials, a
// query, or a fragment; it is validated at construction. Prefer HTTPS
// except for local development endpoints.
func WithBaseURL(url string) ClientOption {
	return clientOptionFunc(func(c *clientConfig) { c.baseURL = url })
}

// WithHTTPHeader adds a header to every request the client makes. It is
// useful for compatible gateways that accept attribution or routing
// headers.
//
// Headers are applied after the SDK has built the request, so a name the
// SDK already sets is overwritten: passing "Authorization" replaces the
// bearer token derived from apiKey. Repeated calls with the same name
// keep the last value.
func WithHTTPHeader(name, value string) ClientOption {
	return clientOptionFunc(func(c *clientConfig) {
		if c.headers == nil {
			c.headers = make(map[string]string)
		}
		c.headers[name] = value
	})
}

// validateBaseURL normalizes and checks a compatible-endpoint URL,
// returning the trimmed form. Trailing slashes are stripped because the
// SDK appends its own path segment.
//
// Errors are returned unprefixed; each constructor adds its own
// "openai: <Ctor>: " so the message names the call the caller actually
// made instead of stacking the package prefix twice.
func validateBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("baseURL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parsing baseURL: %w", err)
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("baseURL must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return trimmed, nil
}

// resolveAPIKey returns the key to send to baseURL ("" is OpenAI's default).
// An empty apiKey falls back to OPENAI_API_KEY only for OpenAI's own API:
// sending that key to any other endpoint would leak it to a third party. A
// compatible endpoint may have no key at all, as local servers need none;
// OpenAI always needs one.
func resolveAPIKey(apiKey, baseURL string) (string, error) {
	if apiKey != "" || !isOpenAIEndpoint(baseURL) {
		return apiKey, nil
	}
	if apiKey = os.Getenv("OPENAI_API_KEY"); apiKey == "" {
		return "", errors.New("OPENAI_API_KEY is not set in environment")
	}
	return apiKey, nil
}

// isOpenAIEndpoint reports whether baseURL is OpenAI's own API, regional
// hosts (eu.api.openai.com) included. Cleartext HTTP does not qualify.
func isOpenAIEndpoint(baseURL string) bool {
	if baseURL == "" {
		return true
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "api.openai.com" || strings.HasSuffix(host, ".api.openai.com")
}

// newClient builds a go-openai client for apiKey.
func (c clientConfig) newClient(apiKey string) (*openai.Client, error) {
	config, _, err := c.sdkConfig(apiKey)
	if err != nil {
		return nil, err
	}
	return openai.NewClientWithConfig(config), nil
}

// newResponsesClient builds a Responses API client for apiKey.
func (c clientConfig) newResponsesClient(apiKey string) (*responsesClient, error) {
	config, key, err := c.sdkConfig(apiKey)
	if err != nil {
		return nil, err
	}
	return &responsesClient{doer: config.HTTPClient, url: config.BaseURL + "/responses", key: key}, nil
}

// sdkConfig resolves apiKey (see resolveAPIKey) and these transport settings.
// Every constructor in the package routes through here so that baseURL
// validation and header injection cannot drift between them.
func (c clientConfig) sdkConfig(apiKey string) (config openai.ClientConfig, key string, err error) {
	baseURL := c.baseURL
	if baseURL != "" {
		if baseURL, err = validateBaseURL(baseURL); err != nil {
			return config, "", err
		}
	}
	if key, err = resolveAPIKey(apiKey, baseURL); err != nil {
		return config, "", err
	}
	config = openai.DefaultConfig(key)
	if baseURL != "" {
		config.BaseURL = baseURL
	}
	if len(c.headers) > 0 {
		config.HTTPClient = headerDoer{base: config.HTTPClient, headers: c.headers}
	}
	if c.detectCut {
		config.HTTPClient = streamDoer{base: config.HTTPClient}
	}
	// go-openai drops response headers from its errors; the doer records
	// Retry-After for calls that ask for it (see retryafter.WithSlot).
	config.HTTPClient = retryafter.Doer{Base: config.HTTPClient}
	return config, key, nil
}

// newClientFor applies opts and builds the client. Shared by the non-chat
// constructors.
func newClientFor(apiKey, ctor string, opts []ClientOption) (*openai.Client, error) {
	var cfg clientConfig
	for _, opt := range opts {
		opt.applyClient(&cfg)
	}
	client, err := cfg.newClient(apiKey)
	if err != nil {
		return nil, fmt.Errorf("openai: %s: %w", ctor, err)
	}
	return client, nil
}

type headerDoer struct {
	base    openai.HTTPDoer
	headers map[string]string
}

// Do copies the request shallowly and clones only its header, the standard
// RoundTripper idiom: req.Clone would deep-copy the header a second time and
// throw the first copy away on every call.
func (d headerDoer) Do(req *http.Request) (*http.Response, error) {
	clone := *req
	clone.Header = req.Header.Clone()
	for name, value := range d.headers {
		clone.Header.Set(name, value)
	}
	return d.base.Do(&clone)
}
