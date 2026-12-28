package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	configmodels "github.com/xhd2015/llm-proxy/lib/models"
	logutil "github.com/xhd2015/llm-proxy/log"
)

// PublicOptions configures the in-memory/programmatic service returned by
// NewFromConfig. It never opens a config file or a log file.
type PublicOptions struct {
	// PublicBase is the client-visible base URL, e.g.
	// http://host/api/llm-proxy/v1. Empty keeps the listen-derived endpoint.
	PublicBase string
	// Logger receives listings and control-plane messages. Nil discards them.
	Logger *logutil.Logger
}

// NewFromConfig constructs an in-process proxy directly from an in-memory
// config. It is the implementation behind lib/sdk.New. It does not read or
// write a config file and does not open a log file.
func NewFromConfig(config configmodels.Config, opts PublicOptions) (*EmbeddedServer, error) {
	data, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("llm-proxy: encode config: %w", err)
	}
	var internal proxyConfig
	if err := json.Unmarshal(data, &internal); err != nil {
		return nil, fmt.Errorf("llm-proxy: decode config: %w", err)
	}
	internal = normalizeProxyConfig(internal)
	if config.ModelListing != nil && strings.TrimSpace(config.ModelListing.CacheDir) == "" {
		// SDK mode is fileless by default. Dynamic listing still works in
		// memory; only an explicit CacheDir opts into persistence.
		internal.disableListingCache = true
	}
	if strings.TrimSpace(internal.Listen) == "" {
		// Validation requires a listen neighbour for the standalone form.
		// An SDK service has no listener; keep the value purely internal.
		internal.Listen = "127.0.0.1:0"
	}
	if internal.Stats == nil {
		// A missing stats block means on in the standalone config. SDK mode
		// must not create a stats file unless the caller asks for it.
		disabled := false
		internal.Stats = &configStats{Enabled: &disabled}
	}
	routes, err := validateProxyConfig(internal)
	if err != nil {
		return nil, fmt.Errorf("llm-proxy: invalid config: %w", err)
	}
	logger := opts.Logger
	if logger == nil {
		logger = logutil.New(io.Discard)
	}
	handler, err := newConfigHandler(internal, routes, logger)
	if err != nil {
		return nil, err
	}
	if base := strings.TrimRight(strings.TrimSpace(opts.PublicBase), "/"); base != "" {
		handler.endpoint = base
	}

	ctx, cancel := context.WithCancel(context.Background())
	server := &EmbeddedServer{handler: handler, cancel: cancel}
	server.wg.Add(1)
	go func() {
		defer server.wg.Done()
		handler.refreshModelListingLoop(ctx)
	}()
	return server, nil
}
