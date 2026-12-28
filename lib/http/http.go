// Package http is the standalone HTTP server entry point for llm-proxy.
// Callers that only need a handler can use NewHandler; callers that own a
// listener can use NewServer or Serve.
package http

import (
	"context"
	"errors"
	"net"
	stdhttp "net/http"
	"time"

	configmodels "github.com/xhd2015/llm-proxy/lib/models"
	"github.com/xhd2015/llm-proxy/lib/sdk"
)

// Server wraps an SDK service and owns the HTTP server lifecycle.
type Server struct {
	service *sdk.Service
}

// NewServer constructs a server from an in-memory config without binding a
// socket. The caller can call Serve with a listener and Close when done.
func NewServer(config configmodels.Config, opts ...sdk.Option) (*Server, error) {
	service, err := sdk.New(config, opts...)
	if err != nil {
		return nil, err
	}
	return &Server{service: service}, nil
}

// NewHandler constructs the mountable HTTP handler. The returned handler owns
// background work; callers needing explicit cleanup should use NewServer.
func NewHandler(config configmodels.Config, opts ...sdk.Option) (stdhttp.Handler, error) {
	server, err := NewServer(config, opts...)
	if err != nil {
		return nil, err
	}
	return server.Handler(), nil
}

// Handler returns the mountable handler.
func (s *Server) Handler() stdhttp.Handler { return s.service.Handler() }

// Endpoint returns the advertised base URL.
func (s *Server) Endpoint() string { return s.service.Endpoint() }

// Close stops the service and its background work.
func (s *Server) Close() error { return s.service.Close() }

// Serve serves HTTP on listener until ctx is cancelled or the server fails.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	httpServer := &stdhttp.Server{Handler: s.Handler()}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.Serve(listener)
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, stdhttp.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
			return err
		}
		err := <-errCh
		if errors.Is(err, stdhttp.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// Serve constructs and serves a server on listener until ctx is cancelled.
func Serve(ctx context.Context, listener net.Listener, config configmodels.Config, opts ...sdk.Option) error {
	server, err := NewServer(config, opts...)
	if err != nil {
		return err
	}
	defer server.Close()
	return server.Serve(ctx, listener)
}
