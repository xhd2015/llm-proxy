// Package sdk is the in-process entry point for llm-proxy. A host process
// supplies a models.Config in memory and mounts Service.Handler() under any
// HTTP prefix; no config file is required.
package sdk

import (
	"net/http"

	core "github.com/xhd2015/llm-proxy/lib/core"
	configmodels "github.com/xhd2015/llm-proxy/lib/models"
	logutil "github.com/xhd2015/llm-proxy/log"
)

// Option configures a Service created by New.
type Option func(*Options)

// Options configures the in-process service.
type Options struct {
	// PublicBase is the client-visible base URL (for example
	// http://host/api/llm-proxy/v1). Empty keeps the listen-derived endpoint.
	PublicBase string
	// Logger receives listing and control messages. Nil discards them.
	Logger *logutil.Logger
}

// WithPublicBase sets the client-visible base URL.
func WithPublicBase(base string) Option {
	return func(o *Options) { o.PublicBase = base }
}

// WithLogger sets the logger; a nil logger discards messages.
func WithLogger(logger *logutil.Logger) Option {
	return func(o *Options) { o.Logger = logger }
}

// Service is an in-process llm-proxy service. It owns background listing work
// and must be closed by the caller.
type Service struct {
	inner *core.EmbeddedServer
}

// New constructs a service directly from an in-memory configuration.
func New(config configmodels.Config, opts ...Option) (*Service, error) {
	options := Options{}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	inner, err := core.NewFromConfig(config, core.PublicOptions{
		PublicBase: options.PublicBase,
		Logger:     options.Logger,
	})
	if err != nil {
		return nil, err
	}
	return &Service{inner: inner}, nil
}

// Handler returns the mountable HTTP handler.
func (s *Service) Handler() http.Handler { return s.inner.Handler() }

// Endpoint returns the advertised base URL.
func (s *Service) Endpoint() string { return s.inner.Endpoint() }

// Status returns the live control-plane snapshot.
func (s *Service) Status() core.StatusReport { return s.inner.Status() }

// RefreshModelListing asks the background loop to probe providers now.
func (s *Service) RefreshModelListing() { s.inner.RefreshModelListing() }

// Close stops background work and releases resources. It is idempotent.
func (s *Service) Close() error { return s.inner.Close() }
