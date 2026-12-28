# llm-proxy public library (`lib`)

`lib` is the public surface of `llm-proxy`. The legacy `open_ai` package is a
compatibility façade for existing callers such as `eluc`.

## Entry points

- `github.com/xhd2015/llm-proxy/lib/sdk`
  - `sdk.New(models.Config, ...sdk.Option)` creates an in-process service from
    an in-memory config.
  - `Service.Handler()` can be mounted under any HTTP prefix.
  - `Service.Close()` stops background listing work.
  - No config file or log file is required.

- `github.com/xhd2015/llm-proxy/lib/http`
  - `http.NewHandler(config, ...sdk.Option)` returns a mountable handler.
  - `http.NewServer(config, ...sdk.Option)` and `http.Serve(ctx, listener, config, ...sdk.Option)`
    own an HTTP server lifecycle.

- `github.com/xhd2015/llm-proxy/lib/cli`
  - Thin command entry used by `cmd/llm-proxy` and the legacy `open_ai.Handle`.

## Package layout

- `lib/types` — protocol/kind/path constants
- `lib/models` — public configuration and report DTOs
- `lib/core` — implementation behind the public entries
- `lib/sdk` — programmatic in-process entry
- `lib/http` — HTTP server entry
- `lib/cli` — CLI entry

## Compatibility

- `open_ai.StartEmbedded(EmbedOptions{ConfigPath: ...})`, `EmbeddedServer`, and
  the existing CLI remain available for current consumers.
- New integrations should use `sdk.New` with `models.Config` rather than a
  config file path.
