# Unified server configuration

## Run and validate

Run all configured routes on one listener:

```sh
llm-proxy --config ~/.config/llm-proxy/config.json
llm-proxy lint --config ~/.config/llm-proxy/config.json
```

The complete runnable form is [`config.example.json`](config.example.json). A model route is selected by its effective `clientModelName`. When that field
is omitted on a base model, it defaults to `providerModelName`. Every effective
client model name, including each variant, must be unique across the whole
configuration. See [Route names vs upstream names](#route-names-vs-upstream-names)
for when that default should not be overridden.

`lint` validates JSON fields and types, provider references, model metadata, and resolved route names without modifying files or contacting providers. It reports independent errors with field paths on stderr and exits 1. Invalid provider declarations suppress dependent protocol errors. A config valid for serving but unavailable for DSH export produces a warning and exits 0. Success prints provider and route counts on stdout. Both `lint --config FILE` and `--config FILE lint` are supported; `lint --help` requires no config file.

Set `modelListing.mode` to `"dynamic"` to probe each provider at start and every `refreshInterval` (default 1h). `models` is then the startup seed and the override list keyed by `(protocol, provider, providerModelName)`; it may be empty. An `http-proxy` provider must set `protocol` in this mode. A model row may set `excluded: true` to drop an advertised id. A model that disappears from a later listing stays routable for `missingTtl` (default 1h) but is no longer listed. A failed probe is served from the last confirmed listing on disk (`cacheDir`, default `~/.llm-proxy/listing-cache`) instead of emptying the provider, and a restart reads that cache before its first probe. Probe results are not written back to `config.json`. See [Dynamic model listing](live-catalog.md).

```json
{
  "listen": "127.0.0.1:8890",
  "log": "/tmp/llm-proxy.log",
  "providers": [
    {
      "name": "commandcode",
      "kind": "commandcode",
      "subscription": true,
      "home": "~/.commandcode"
    },
    {
      "name": "codex",
      "kind": "codex",
      "subscription": true,
      "authFile": "~/.codex/auth.json"
    },
    {
      "name": "grok",
      "kind": "grok",
      "subscription": true,
      "home": "~/.grok"
    }
  ],
  "models": [
    {
      "protocol": "anthropic-messages",
      "provider": "commandcode",
      "providerModelName": "deepseek/deepseek-v4.1-flash",
      "clientModelName": "deepseek-v4.1-flash",
      "effortMapping": {
        "low": "low",
        "medium": "high",
        "high": "high",
        "xhigh": "max",
        "max": "max"
      },
      "variants": [
        {
          "agentRunners": ["dsh"],
          "clientModelName": "deepseek-v4.1-flash-from-dsh",
          "adjustUsageForDSH": true
        }
      ]
    },
    {
      "protocol": "openai-responses",
      "provider": "codex",
      "providerModelName": "gpt-5.6-terra",
      "variants": [
        {
          "agentRunners": ["grok"],
          "clientModelName": "gpt-5.6-terra-from-grok",
          "feedToGrokCli": true
        }
      ]
    },
    {
      "protocol": "openai-responses",
      "provider": "grok",
      "providerModelName": "grok-4.6"
    }
  ]
}
```

`subscription: true` uses the built-in endpoint for the provider when
`baseUrl` is absent. A provider with `subscription: false` must declare
`baseUrl`. `kind: "http-proxy"` forwards requests to that URL without
subscription transformations. It may declare exactly one of `token`,
`tokenFile`, or `dummyToken`; when present, that value is sent upstream as
`Authorization: Bearer`. `token` is an inline secret. `tokenFile` is a path to
a plaintext file that is trimmed and re-read on every request so a rotated
file is picked up without restarting. `dummyToken` is a compatibility alias of
`token`; use a non-secret placeholder such as `PROXY_MANAGED` only when the configured upstream accepts it. A provider may instead
declare `credentials`, an array of those same account fields (`home`,
`authFile`, `baseUrl`, `token`, `tokenFile`, `dummyToken`) plus optional
`name` and `selected`. The first entry with `selected: true` is used; if none
are selected, the first entry is used. Do not set both `credentials` and the
legacy flat auth fields. Extra `selected: true` values after the first produce
a warning. `name`, `kind`, `subscription`, and `version` stay on the provider.
Restart the proxy after changing which credential is selected. Use the full upstream API `baseUrl`, including its `/v1` path. The proxy strips
its own incoming `/v1` prefix and joins the remaining request path onto that base.
For example, `https://gateway.example/one/v1` receives `/one/v1/responses`, while
`https://gateway.example/two/v1` receives `/two/v1/messages`. Configure these as
separate `http-proxy` providers when their API bases or protocols differ. No
provider name, hostname, port, or path spelling selects special handling.

An `http-proxy` provider may set `sessionHeader` to the upstream conversation
header (OpenCode Go uses `x-opencode-session`). The proxy forwards that header
when the client already sent it, and otherwise copies the first nonempty value
from `sessionHeaderSources` (default `x-dsh-session-id`, `X-Session-Id`,
`Session_id`, `x-request-session`). Clients such as DSH send a generic
`x-dsh-session-id` plus `x-agent-runner`; the proxy maps only the session id
onto the provider header. It does not invent a session id when none arrived.

An `http-proxy` provider may set `hostHeader` to override the upstream HTTP
`Host` header while connections still go to `baseUrl`. This lets a forwarded
port use a local base URL such as `http://127.0.0.1:31120/compass-api/v1` while
the upstream routes requests by hostname. The override also applies to the
provider's `GET {baseUrl}/models` listing; omit it to keep the `baseUrl` host.

Variants cannot change `protocol` or `providerModelName`. An OpenAI Responses
route exports to Codex directly; an Anthropic route requires `anthropic2openai`
when a Responses client needs it. Do not add an adapter to a native Responses route.

A model or variant may declare `protocolAdapter` to expose a second,
translated client surface in addition to the one `protocol` specifies. The
upstream exchange is always defined by `protocol`; by default clients use the
same protocol. The adapter names the bridge in `{upstream}2{client}` form and
must be compatible with the model's protocol: today the only supported value
is `anthropic2openai`, which requires `protocol: "anthropic-messages"` and
lets OpenAI Responses clients (Codex) call the model through `/v1/responses`
while DSH and Grok clients keep using `/v1/messages` unchanged. The proxy
translates the Responses request into a `/v1/messages` request and the
Anthropic JSON/SSE response back into Responses JSON/SSE, transporting
reasoning effort as `output_config.effort` so the route's `effortMapping`
still selects the upstream effort. `protocol=openai-responses` with
`protocolAdapter: "anthropic2openai"` fails validation. Variants inherit the
adapter when omitted and may override it.

For Command Code routes, the proxy emits each tool call once the upstream sends its final name and arguments. The name must match a tool in the request and the arguments must be a JSON object. An invalid or incomplete call returns an Anthropic `api_error` with `error.code: "INVALID_TOOL_ARGUMENTS"`. If the model reaches its output limit before completing a call, the response omits that partial call and ends with `max_tokens`.

Native `/v1/messages` requests that send `thinking.type=enabled` are rewritten
to `thinking.type=adaptive` plus `output_config.effort` when the model requires
adaptive thinking (Claude 5 / Opus 5 family, or `compat.forceAdaptiveThinking`).
That rewrite lives in `pkgs/anthropicthinking`, not in the Responses converter.
`dsh-models` emits `compat.forceAdaptiveThinking: true` for those models unless
the config already set the flag, so DSH sends that form itself.

Variants inherit the base model's protocol, provider, provider model name, and
behavior. A model or variant may also define `displayName`, `inputs`,
`contextWindow`, `maxTokens`, `compat`, `protocolAdapter`, `baseInstructions`,
and `reasoning`. `reasoning` is a
required base-model object with `disabled`, and, when enabled,
`defaultEffort` plus `effortsMapping`. Variants replace the complete reasoning
object when they define one and inherit it when omitted. Variants merge
`compat` and inherit every omitted metadata field. A variant may override
`clientModelName`, `noImage`, `adjustUsageForDSH`, `feedToGrokCli`, and
`effortMapping`. `agentRunners` may
contain `codex`, `grok`, and/or `dsh`; omitted, `null`, and `[]` match every
runner.

`inputs` contains objects such as `[{"type":"text"},{"type":"image","disabled":false}]`. A model with omitted, null, or empty `inputs` supports text and image. A nonempty list supports only its entries whose `disabled` is not true. Types must be `text` or `image`, with no duplicates. Variants inherit omitted or null `inputs`; an explicit empty list resets support to text and image. The legacy `input` field is rejected. `noImage` remains a separate request transformation option.

Generate runner-specific configuration without starting the server:

```sh
llm-proxy --config ~/.config/llm-proxy/config.json codex-models
llm-proxy --config ~/.config/llm-proxy/config.json grok-models
llm-proxy --config ~/.config/llm-proxy/config.json dsh-models
llm-proxy dsh-models --config ~/.config/llm-proxy/config.json
```

For a requested runner, matching variants replace their base model in generated
output. If no variant matches, the base model is printed.

`dsh-models` emits a Cordis patch for the `llm-pi-ai` entry, grouping routes by provider and protocol under `config.providers`. Merge it into `$DSH_HOME/profiles/web/cordis.patch.yml` (`~/.dsh/profiles/web/cordis.patch.yml` by default), preserving the other patch entries. Earlier DSH releases used a `llm-proxy-providers` mapping in `settings.yaml`; the exporter no longer writes that format. Each provider includes an `apiKeyEnv` reference derived from its uppercase name with punctuation replaced by underscores and `_API_KEY` appended (for example, `CODEX_API_KEY`). Names beginning with a digit receive a `LLM_PROXY_` prefix. Store a nonempty placeholder under that reference in DSH credentials or its launch environment; upstream subscription credentials remain owned by the proxy. Generated model `input` lists contain resolved capabilities and use compact flow lists. Reasoning levels are quoted strings; provider labels and model ids are encoded as YAML scalars so punctuation, boolean-looking ids, and line breaks retain their values. Export fails without partial output if a model has no enabled inputs.

`codex-models` emits a `~/.codex/config.toml` snippet with the provider block and the default `model`, followed after a `# ----- Model catalog -----` delimiter by a Codex model catalog JSON. Saving that JSON as `~/.codex/llm-proxy-codex.json` makes every exported model switchable in Codex's `/model` picker with display names, context windows, and reasoning levels. The catalog has one entry per exported route: `slug` is the client model name, reasoning levels are the route's `effortsMapping` keys that Codex accepts (`minimal`, `low`, `medium`, `high`, `xhigh`), the default level is `defaultEffort` when Codex supports it, and `context_window` and `input_modalities` mirror the route metadata. Routes exported for Codex are the `openai-responses` routes plus anthropic-messages models that set `protocolAdapter: "anthropic2openai"`; models whose provider kind is `codex` remain excluded, and the preview notes unadapted anthropic-messages models with the setting that would include them.

By default the catalog also includes the native models captured from the Codex binary's bundled catalog (`codex debug models --bundled`), so enabling `model_catalog_json` keeps the built-in GPT models pickable alongside the proxy models: proxy entries come first, slug collisions resolve in favor of the proxy route, and picker priorities are reassigned sequentially. The plain `codex debug models` refresh is deliberately not consulted: once `model_catalog_json` is installed it renders that catalog instead of the native one, which would make the capture self-referential. Because the merged catalog is a superset of Codex's own picker, the generated TOML emits `model_catalog_json` uncommented; the comment records the Codex version the native models were captured from — regenerate the export after upgrading Codex. Proxy models also get a real agent prompt: codex requires `base_instructions` on every catalog entry, and the export derives it from the shortest bundled prompt with the GPT identity header replaced by a model-neutral one ("You are Codex, a coding agent. You and the user share one workspace, ..."), so third-party models receive codex's operating guidance (editing constraints, autonomy, skills, communication rules) without GPT identity. A model or variant may set `baseInstructions` to override the prompt outright; without a bundled capture the entry falls back to the minimal "You are Codex, a coding agent.". If the capture adds no models (codex missing, or every native entry collides with a proxy route), the export degrades to proxy-only with a truthful comment, a `warning:` on stderr (exit code stays 0), and a diagnostics warning in the editor. `--no-merge-native` emits a proxy-only catalog directly and comments the `model_catalog_json` line again (a proxy-only catalog replaces the whole picker, dropping the built-in models). Codex configuration warnings follow the selected provider table and check its actual `base_url` and `wire_api`; the provider key can have any name. The web editor's Codex preview has the same behavior behind a `Merge Native` checkbox (default on, remembered per browser); it captures the bundled catalog once per editor process, and the catalog preview file carries a note reporting how many native models were merged. The editor encodes the current tab, preview runner, and preview file in the URL (`?tab=preview&runner=codex&file=llm-proxy-codex.json`) so a link reopens that view. The Models tab also encodes the open model (`?model=<clientModelName>`; a variant uses the variant's client name and a base model with an empty client name falls back to `providerModelName`), so a link or reload reopens the same model with its branch expanded, and an unknown name selects the first model. A `Form` / `JSON` switch on the model header swaps the field grid for a Monaco JSON editor over exactly that model or variant object (the variant links are the `variants` key inside the base JSON). The JSON editor is served the same vendored bundle as the preview diff and is backed by `/model.schema.json`: property names complete as you type, unknown keys and wrong enum values are marked as errors, and valid input replaces the draft immediately while invalid input leaves the last valid model in place until the JSON parses again. `edit=json` stays in the URL while JSON mode is open, so reload and the next model open in JSON too; returning to `Form` with invalid JSON is refused until it parses. The Codex preview reads on-disk `~/.codex/config.toml` (or `$CODEX_HOME/config.toml`) and shows at most two warnings when `model_provider` is not `"llm-proxy"` or `model_catalog_json` does not point at the generated catalog file. Selecting the `llm-proxy-codex.json` preview file shows an install button that writes the generated catalog to `$CODEX_HOME/llm-proxy-codex.json` (or `~/.codex/llm-proxy-codex.json`): `Create` when the file does not exist, `Update` when it differs from the generated content, and a disabled `Updated` once it matches. The button writes exactly what the preview shows — the current draft and merge state — atomically, and is a no-op when the file is already identical. The proxy serves upstream credentials itself, so the generated snippet carries no auth keys and never sets `requires_openai_auth`.

## Route names vs upstream names

`clientModelName` is what a client asks the proxy for; `providerModelName` is
what the proxy sends upstream. Omitting `clientModelName` makes them equal,
which is the honest default: the name you call is the name the gateway
receives. Set `clientModelName` only when you want an alias, and remember the
alias exists nowhere upstream — gateway logs, gateway-side routing, and
per-model pricing all see `providerModelName`.

A gateway may itself route a public model id to another implementation. That is
upstream behavior: llm-proxy forwards the configured `providerModelName` unchanged
and does not infer mappings from names or read another application's local state.
Use only ids advertised by the corresponding endpoint; keep a human explanation
in `displayName` if needed. Preserve existing aliases and defaults when updating
catalogs.

### HTTP model catalogs

Each configured HTTP provider is probed independently with `GET {baseUrl}/models`.
The base already includes `/v1`; the editor does not append another `/v1`, search
other paths, follow redirects, or fall back to another provider's catalog. Page
load lists providers without making network requests or reading token files.
**Probe /models** explicitly refetches one catalog; **Compare** uses its ten-minute
cache or queries that same endpoint when stale. Caches are separated by endpoint
and credential. A failed or empty response marks only that catalog incomplete.
Reads are bounded to 30 seconds and 1 MiB, and concurrent reads of the same catalog
are refused.

The model list must contain a JSON `data` array. Each usable entry supplies an
`id`, with optional `reasoning_efforts` and `default_reasoning_effort`. Unknown
extension fields are ignored. No product detection, local role map, or database
lookup is performed. Select `openai-responses` or `anthropic-messages` explicitly
before Probe or Compare. The selection is page-local and is not written to the
configuration or inferred from existing models, URLs, ports, or model names. A
Compare deep link without a selection asks for the protocol instead of guessing.
No seed route is needed, and an empty model list does not prevent discovery.

The generated pane is a pure projection of the normalized `/models` response
bound to that explicit provider/protocol target. Models follow `data` order;
fields use a fixed template, and client names are always `<provider>/<id>`.
Changing existing model order, JSON key order, aliases, fields, variants, or other
providers cannot change generated bytes. Existing routes are never used as
templates. Complete reasoning metadata produces identity effort mappings and the
advertised default. Missing or incomplete metadata uses reasoning disabled as a
fixed local policy, not an upstream capability claim. When input modality metadata
is unavailable, generated routes explicitly enable both text and image as the
local default, not as a verified upstream capability. They do not invent context
limits or other capabilities.

The editable on-disk pane retains that provider's current objects, field order,
and aliases, including models the catalog no longer advertises. Those old routes
are **not** copied into the generated pane. Comparison counts and name-conflict
warnings may depend on the existing config, but conflicts never filter generated
models. Saving continues to validate the edited right pane and the complete
configuration, check its revision, and make a backup; discovery never saves or
verifies inference. Other runner catalogs keep their existing merge behavior.

## Browser editor

```sh
llm-proxy web --config ~/.config/llm-proxy/config.json
llm-proxy --config ~/.config/llm-proxy/config.json web
llm-proxy web --help
```

The command opens an embedded editor in your default browser and serves it on an automatically assigned `127.0.0.1` port until Ctrl+C. If browser launch fails, open the printed URL manually. The printed URL is directly usable without a token. The editor requires no frontend installation or internet connection.

**A running proxy serves the same editor.** `llm-proxy --config FILE` prints `Web:` and `Stats board:` URLs, and answers them itself:

| Path | Serves |
|---|---|
| `/web` | 301 to `/web/` |
| `/web/` | the editor, identical to `llm-proxy web` |
| `/web/stats` | the read-only stats board |
| `/web/api/*` | the editor's API, under the same prefix |

Both entry points serve one copy of the embedded assets: every reference inside is relative, and the page derives its own base from the module URL, so `/web/` and `/` behave identically. `llm-proxy web` remains the entry point for a config whose proxy is stopped, on another machine, or under another user.

The editor is served **only when `listen` is loopback** (`127.0.0.1`, `::1`, `localhost`). It writes `config.json` and runner files, and a proxy bound to `0.0.0.0` or a LAN address would otherwise expose an unauthenticated config writer to every reachable machine. On a non-loopback bind the proxy prints a `warning:` and answers `/web*` with 403. Use `llm-proxy web --config FILE` there instead.

Models shows a three-level provider → base model → variant tree grouped by configured provider name in config order. Providers start expanded; base-model branches start collapsed. Select a provider to edit its settings, a base model to edit its fields, or a variant to edit only its overrides. Add model is scoped to its provider. Search includes matching descendants and their ancestors, temporarily expanding results without changing saved expansion state. Missing and unknown provider references remain visible for repair. The Providers tab also offers direct provider editing. Raw JSON exposes all fields, including listener and logging settings, and can repair malformed config. Forms preserve omitted and null fields until edited; variants retain their inheritance. Form changes format the JSON with two-space indentation. Raw edits retain the submitted text. Drafts stay in browser memory, not browser storage.

Validation and the DSH, Codex, and Grok previews use the current draft without writing files or contacting providers. Each preview matches its corresponding `*-models` command, including runner variants, protocol filtering, and native-provider exclusions. Export failures affect only that runner’s preview. Save is explicit and repeats config validation on the server; config errors prevent saving, but export warnings do not. Each preview exposes its generated files as tabs: DSH offers `llm-proxy-dsh.yaml`, Grok offers `llm-proxy-grok.toml`, and Codex offers the `llm-proxy-codex.toml` snippet plus the optional `llm-proxy-codex.json` model catalog. Copy and Download export the selected file; TOML and YAML exports are snippets to merge, not complete replacement files.

The DSH preview also checks `$DSH_HOME/.credentials.yaml` (`~/.dsh/.credentials.yaml` by default) for the `apiKeyEnv` names the export generates. Missing or empty refs are listed as a warning: DSH hides those providers in the model picker until a nonempty placeholder exists. **Add placeholders** writes `PROXY_MANAGED` for missing refs only, never overwrites existing keys, and never returns credential values to the browser. The DSH export also offers **Diff**, which compares the generated `llm-pi-ai` entry with that entry in the Web profile’s `cordis.patch.yml`: the left pane is the generated preview and is read-only, and the right pane is the on-disk entry and is editable. Edit the right pane and press **Save** to write it back. Save replaces only that entry; neighbouring entries, comments, and Cordis `!!js` expressions remain untouched. A pasted patch list is reduced to the one provider entry. Empty submissions, malformed YAML, duplicate provider entries, a different plugin name, and a missing `config.providers` mapping are refused before writing. Each changed save creates a private sibling `cordis.patch.yml.backup-*`, then replaces the patch atomically under the profile’s `package.json.lock`, shared with DSH’s settings editor. Save checks the complete file’s checksum again under that lock; a conflict shows **Save blocked**, and **Reload file** re-reads the entry after confirmation. The editor never removes a lock it did not create. Open the Web profile once before using Save so its directory exists. DSH Web reloads patch changes live. This destination is specific to Web; manually using `$DSH_HOME/cordis.patch.yml` shares routes across profiles, but its higher priority prevents Web settings from overriding those routes. The Codex catalog keeps its own Create/Update flow. The Grok export also offers **Diff**, which compares the generated `[model.*]` tables against the model run in `$GROK_HOME/config.toml` (`~/.grok/config.toml` by default). That comparison is **read-only**: Grok's model tables are shared with other tools, so the same model id can point at a different proxy in your file than in the export (for example a `gateway-b-model` entry routing to another local proxy, with its own upstream `model` and `api_key`). The diff reports how many keys both sides define, which of those differ, and how many the export would add, and never writes the file — `POST /api/diff` and `POST /api/sync` answer 404 for it. Runner settings change only through an explicit Save.

Models also compares the draft against the model catalog each agent runner ships. Every row names the catalog source and version, how many models it advertises, and what syncing would change: `~/.codex/models_cache.json` (refreshed by Codex itself), `~/.grok/models_cache.json` (written by `grok models`, which the row can run from the editor through **Run grok models**; the row stays highlighted until that file exists), and the Command Code catalog compiled into llm-proxy, which therefore only changes by updating llm-proxy. **Compare** reuses the previews' diff component over two files: the left pane is a generated `config.<provider>.generated.json` holding that provider's routes as the catalog proposes them, and the right pane is `config.json` holding the same provider's routes as they are on disk. Both panes carry the complete model objects, in the order `config.json` writes them, so the diff is the file difference and nothing is abridged. The generated pane takes the catalog `contextWindow` for a route the catalog declares, keeps every other field as written, appends routes no configured route serves (seeded with the provider's existing `inputs`, `reasoning`, and `compat` so they validate), and leaves routes the catalog does not list alone — curated `displayName` values therefore never show as deletions. The right pane is editable, and **Save** writes it back through the ordinary draft Save: the pane's entries replace every route of that provider, so an edited line is an edit, an added line is an addition, and a line you delete is removed from the config after a confirmation that names the routes. Save validates the whole draft first, then writes `config.json` under the same revision guard and `*.backup-*` convention as Save config; a stale revision shows **Save blocked** and **Reload** re-reads the config and the catalog together after confirmation. Because Save writes the whole draft, unsaved Raw JSON edits land as well. Restart the proxy separately to apply the config. **Run grok models** (and any future runner refresh) executes one fixed argv server-side, without a shell and with a 60-second timeout; the browser cannot pass arguments, and the request passes the same same-origin checks as every other editor request.

Each changed save creates a private sibling `config.json.backup-*` file containing the previous bytes, then replaces the selected file atomically while preserving its permission bits. Backups remain until you remove them. External edits detected before replacement reject the save; Reload discards your draft after confirmation and reads the current file. Do not edit the same file concurrently with a noncooperating writer during the final replacement. The editor resolves a symlink at launch and edits its target, without replacing the symlink. Configs must be regular files no larger than 4 MiB.

The local API is unauthenticated: local processes can read and edit the selected config while it runs. It binds only to loopback, checks Host and Origin, rejects cross-origin browser API requests using Fetch Metadata when available, and accepts only JSON writes. It exposes only the selected config, the DSH provider entry a preview owns, and the names of missing DSH `apiKeyEnv` refs, never arbitrary file paths or credential/auth-file contents. Config values can include sensitive data: the Raw JSON view displays them, and backups contain them. Saving does not reload a running proxy, and no runner file is written until you press Create or Update in the Previews tab.

Editable on-disk Monaco panes in Previews and Models Compare support **Cmd+S** on macOS and **Ctrl+S** on Windows/Linux. The shortcut is scoped to the focused editable pane and uses the same Save button, validation, backup, and conflict guards; it never submits unchanged or blocked panes. JSON Monaco editors, including both sides of JSON diffs and the single-model editor, provide native folding arrows and fold/unfold commands. Folding changes only the view, not file content or dirty state; saving a folded pane still writes its complete contents. The Raw JSON textarea is unchanged.

Save-removal, delete, reload, and discard confirmations use one app-styled native HTML dialog, not browser `confirm()` prompts. Destructive actions show explicit labels and scrollable affected-item lists; Cancel is focused initially, Escape cancels, Tab remains inside the modal, and focus returns afterward. Confirmation does not replace server validation, revision checks, or backups. The browser's tab-close/reload warning remains native because browsers control that safeguard.

### Per-round statistics and the Stats tab

The proxy records one event per proxied round: a request/response exchange it served. Each event is one compact JSON line in a daily file under `~/.llm-proxy/stats/` (`stats-YYYY-MM-DD.jsonl`); set `stats.dir` to move the directory, or `"stats": {"enabled": false}` to stop recording. Recording is on by default and costs the request path only an enqueue: a bounded queue plus one writer goroutine flush every second and `fsync` every ten seconds, so a slow disk cannot hold a response.

```json
{"provider":"commandcode","model":"deepseek/deepseek-v4.1-flash-from-dsh","account":"xhd2015","agent-runner":"dsh","session-id":"ses_f4c9b7","token":{"count":1843,"countSource":"usage","firstAt":"2026-12-08T19:57:33+08:00","lastAt":"2026-12-08T19:57:36+08:00","durationMs":3120,"firstTokenMs":412}}
```

Two durations describe a round and they answer different questions. `firstTokenMs` is the wait, measured from the instant the request reached the proxy to the first token-bearing event: it includes routing, the upstream connection, and the model's own latency. `durationMs` is the window from the first token to the last. Their sum is roughly what a user waits for, and a round with no streamed token (a buffered response) has neither, so both are 0 rather than a guess.

`provider` and `model` are the configured provider name and the client-facing model id, so the pair matches what a client asked for and a variant stays distinct from its base. `account` is the credential that answered, which makes multi-credential load visible for Command Code and OpenCode Go; a provider with a single credential omits it. `agent-runner` comes from the `x-agent-runner` request header and `session-id` from the provider's `sessionHeader` (or the first of `x-dsh-session-id`, `X-Session-Id`, `Session_id`, `x-request-session` that is present); both are omitted when the client sent none.

`token.count` is the output token count from the upstream `usage` block (`countSource: "usage"`); a stream that reports no usage falls back to counting token-bearing events (`countSource: "events"`). `firstAt` and `lastAt` are the first and last token-bearing stream event, as RFC3339 strings in the local offset, so they are equal inside one second while `durationMs` keeps the sub-second window. A buffered, non-streaming response has no token window: `durationMs` is 0, which keeps its tokens in the totals while keeping it out of every rate. A round that produced no tokens at all is not recorded.

The **Stats** tab in the editor renders the aggregate. It reads `POST /api/stats` with `{"window":"24h","groupBy":"provider-model","runner":""}`; the proxies also answer `GET /_llmproxy/stats?window=&groupBy=&runner=`, which eluc and scripts read. Both accept `window` (`1h`, `24h`, `7d`, `30d`) and `groupBy` (`provider-model`, `provider`, `account`, `user`) and answer 400 for anything else rather than silently defaulting. Aggregation streams the day files that can contain the window and keeps only running totals, so a month of traffic never lands in memory; files outside the window are skipped by name. Malformed lines are counted in `skipped` and reported, not fatal.

`groupBy=user` splits the traffic by the identity an authenticating proxy put on each request (`X-Llm-Proxy-User`), which llm-proxy only believes from a loopback caller. One row per identity: a user who reached several providers stays one row and reports the providers as a column, because "who used how much" is a different question from "through which provider". Rounds that carried no identity are neither dropped nor hidden -- they form a single `(unattributed)` row, pinned last so the signed-out majority on an unauthenticated deployment cannot bury the real users, and each row's `share` is its slice of the window's tokens. `sessions` and `providers` distinguish one long session from many clients at a glance.

The board carries `users` and `attributed` in every grouping, not only in a by-user one, and `attributed` counts the rounds that named an identity. The By user card renders whenever the window holds rounds, including when every one of them is unattributed: "nobody signed" is an answer, and hiding the card would make it indistinguishable from a board that cannot attribute at all. A model row also names its users, so the search box finds a model by the person who used it. Summing the By user rows reproduces the round total beside them, which is the property that keeps the table honest.

A buffered body is parsed once when the response completes, not line by line: it usually ends without a trailing newline, and a pretty-printed one spans lines, so neither a line scanner nor a trailing-line flush would see its `usage`. `/v1/chat/completions` is sniffed as chat even though it shares the `openai-responses` route protocol, because a chat stream carries `choices[].delta` rather than responses deltas; without that split a chat round would record its token count but no token window, and therefore no rate.

The first-token wait is reported as p50 and p95 rather than a weighted average: latency is a distribution whose long tail is the part users notice, and a weighted mean hides it. A row whose rounds did not measure the wait — every row written before this field existed, and every buffered round — is excluded from those percentiles instead of counting as a zero-second wait, so history does not drag the median to zero. Every percentile in the board uses nearest rank, so a quiet model's p95 is its maximum rather than a repeat of its p50.

#### Health: did anything arrive in time

A rate says how fast tokens flowed once they started; it cannot say whether an answer arrived before the user gave up. A provider that answered in 3s all morning and 58s all afternoon reports one comfortable p50 while being unusable, and no percentile can express that, because the two regimes average into a number that describes neither.

**Provider health** is that missing question: of the rounds the proxy could actually measure, how many were fast enough. A round passes when its first token arrived within `waitMs` **and** it then emitted at least `minRate` tokens per second. The strip sits above the KPI row, one line per provider, ordered by traffic rather than by score — a provider that served one slow request is 0% healthy and must not lead the list.

```json
"stats": {
  "dir": "~/.llm-proxy/stats",
  "health": {"waitMs": 30000, "minRate": 20, "minCoverage": 80}
}
```

All three fields are optional and a zero or absent one takes its default (`waitMs` 30000, `minRate` 20, `minCoverage` 80), so stating one threshold does not silently zero the others. They live in the config rather than in the page because health is a claim about what "fast enough" means for this deployment: a browser-only setting would let two readers of the same jsonl disagree about whether a day was healthy. The board echoes the values it used (`healthBudgetMs`, `healthMinRate`, `healthMinCoverage`) so a stored board stays readable after the defaults change.

Three properties keep the percentage honest, and each of them is a case where the obvious formula lies:

- **The denominator is judged, not rounds.** A round whose first token was never observed — the shape of a protocol the sniffer does not recognise — is not evidence of health *or* of sickness. Counting it as a failure would score an unmeasurable provider 0 and send someone hunting for a cause that is a measuring gap.
- **Coverage is reported beside the figure**, and below `minCoverage` the percentage is withheld entirely. The board renders that as a dash, never as 0%: an absent figure means "not enough measured traffic to judge", which is a different claim from a zero pass rate. The raw `judged` and `passed` counts are still sent, so a reader can see what was measured even when no verdict is offered.
- **A round with no emit window is judged on latency alone.** Its rate is undefined, not low — either the whole answer arrived as one event or the body was buffered. Failing it would blame a provider for a measurement the sniffer could not take.

Each line also carries the **floor**, the smallest measured first-token wait, because it is what separates the two ways a provider gets slow: a floor that rises and falls with load is a queue, while a floor that sits at a fixed value regardless of traffic is a stage that got slower. The percentage says how often a round was slow; the floor says what kind of slowness it was. A `recentPercent` over the trailing fifteen minutes is reported on the same coverage terms, so a provider that degraded this afternoon is visible while the window-wide figure still looks acceptable.

A model row reports the same verdict as its provider, plus a qualifier under its TTFT cell: the share of rounds over budget and the current floor, or `not measured` when nothing was measurable. Without it, `4.9s / 65.3s` reads as a healthy model with a fat tail, and a bare dash is indistinguishable from a good result.

Health describes answered requests only. A failed request produces no round at all (see "A round that produced no tokens at all is not recorded"), so health cannot fall when a provider refuses traffic; a provider that rejects 30% of calls and answers the rest quickly scores *better* than one that is merely slow. Until failures get their own record, read health beside coverage and never as a liveness check.

A model's `tok/s` is token-weighted (Σcount ÷ ΣdurationMs) and its `p50`/`p95` come from per-round rates, which is why the two disagree: the weighted figure answers "how fast did this model emit tokens overall", the percentile answers "how long did a typical round take". The bar behind each figure shows the weight and marks the median. The page also lists the load per account, the split per agent runner, and the newest rounds, whose `first token` column shows the wait for that individual round. `window`, `groupBy`, and the runner filter are carried in the URL so a link reopens the same view; the search box only hides rows already on the page and stays local. The runner filter is an aggregate control, not a row filter: it changes the KPIs, the provider groups, and the recent list, and the dropdown keeps offering every runner the window saw so selecting one does not lock the page into it. The tab reads files that the proxy writes, so it never touches the draft, never enables Save, and needs no confirmation to leave.

`stats.dir` is resolved the same way by the proxy and the editor, so `llm-proxy web --config FILE` shows what the running proxy recorded even though they are different processes. The dashboard still reads the directory when recording is disabled, so switching recording off does not hide existing history.

### Conversation dumps for auditing

Statistics count a round; a dump keeps what the round said. Turning it on writes each whitelisted session's conversation to `~/.llm-proxy/sessions-dump/<user>/<session>/`, which is what makes a gateway's traffic auditable after the fact.

```json
"sessions": {
  "dump": {
    "dir": "~/.llm-proxy/sessions-dump",
    "usersWhitelist": { "xhw404-cq": true }
  }
}
```

Dumping is **off by default** and is enabled per user, unlike the stats table: a conversation is content, not a counter, so writing it to disk must be a deliberate choice. A missing block, or a block that enables nobody, writes nothing. `usersWhitelist` maps a user name to whether that user's traffic is kept; `"*": true` keeps everyone. `dir` defaults to `~/.llm-proxy/sessions-dump` and is expanded the same way as `stats.dir`.

The user is the same identity the stats board uses (`X-Llm-Proxy-User`, believed only from a loopback caller), so the dashboard and the dump never disagree about who a request belonged to. A request with no session id is not dumped at all: without a session there is no conversation to append to, and inventing one would file every anonymous request as its own session. An empty identity is filed under `default`; the shipped whitelist names real users only, so that directory stays empty until an admission policy asks for it.

Two optional caps exist and are **unset in this release**: `maxMessageBytes` truncates a single stored message (marking it `"truncated":true`), and `maxSessionBytes` stops a session's journal after writing a `capped` sentinel. Leave them out until real journals show what a session costs; the journal's own size is the measurement.

#### Why a request does not duplicate the history

Every model request re-sends the whole conversation. Storing that verbatim would keep the same history once per turn, so a session of 200 turns would hold the conversation 200 times. The dumper instead keeps a digest per stored message and appends only the tail the client added:

```
stored:   [user: read a.go] [assistant: tool_call read] [user: tool_result ...]
request:  [user: read a.go] [assistant: tool_call read] [user: tool_result ...] [assistant: The file returns 42.] [user: thanks]
appended:                                                                    ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
```

The assistant turn written from the *previous* response is what the client echoes this turn, so the alignment passes straight through it and the new tail starts at the genuinely new message. That is also why a restart is safe: the journal is its own prior state, so a new process re-reads it instead of re-dumping everything.

When the stored history is not a prefix of the request, the dumper keeps every stored line and writes a `rewind` event recording where the fork happened, because deleting evidence is worse than recording that the client changed its mind. The reason distinguishes three cases that would otherwise look alike:

| `reason` | Meaning |
|---|---|
| `pending-answer` | The ordinary case. Everything stored past the common prefix is an answer this dumper wrote and the client has not echoed back yet — it sent its next turn, it did not rewrite anything. |
| `history-rewritten` | A client turn that had already been stored is now missing or different: compaction, truncation, or an edited turn. |
| `continuation` | The request carries `previous_response_id` and relies on server-side state, so its input is a pure delta and is not diffed at all. |

Splitting the first two matters: without it every normal turn would be recorded as tampering, and a real rewrite would be invisible in the noise. Each message line carries `fromResponse` for the same reason, so a reader can see which lines came from the upstream answer.

Alignment digests cover the visible content of a message, not its reasoning: Anthropic-style clients strip thinking when they echo an assistant turn, so a digest that included it would never match and every turn would look rewritten. The reasoning is still stored in full. Tool arguments are compacted before hashing, and a large integer inside one keeps its literal form instead of being rounded through a float.

Content itself is never reduced to a digest. An inline image keeps its full data URL, with its media type and encoding recorded beside it; a remote image keeps its URL. A hashed image would let a reader prove a picture was there while leaving the model's actual input unrecoverable, which is the opposite of an audit.

#### Files

```
~/.llm-proxy/sessions-dump/
└── xhw404-cq/
    └── session-5ffa37d6-160c-ab14-a25c-09b9cac82fed/
        ├── session.json          the immutable header: schema, user, session, createdAt
        ├── messages.jsonl        the conversation: one line per message, plus events
        ├── rounds.jsonl          one line per request: route, status, byte counts, what was appended
        ├── rounds/
        │   └── 20261211T115928.885/
        │       ├── response.txt  every byte the client received
        │       └── meta.json     status, byte counts, request size and hash, headers
        └── title-gen/            a child session: see "Title-generation requests"
            ├── session.json      schema, user, session, parent, role, createdAt
            ├── messages.jsonl
            ├── rounds.jsonl
            └── rounds/<round>/
```

**A child session says what it is.** `session.json` version 2 added `parent` and `role`, so a nested directory explains itself: `parent` names the session it belongs to and `role` says why it exists (`title-generation`). A root session omits both. A reader that only understands version 1 still finds every file it looks for; it simply cannot tell a child from a root on its own.

**No request is stored twice.** A model request re-sends its whole conversation, so keeping a per-turn copy of the request would write the same history to disk again every turn — the duplication this package exists to avoid. Instead each message is stored once, as the item that carried it, and a round's request is *reconstructed* from those items plus the envelope in force. `rounds/<round>/` therefore holds only the response and the metadata; `meta.json` keeps the request's size and sha256, so its byte identity is verifiable without keeping the bytes.

`Rebuild` does that reconstruction:

```go
requests, err := sessions.Rebuild(".../messages.jsonl")
body, err := requests[len(requests)-1].Body("input")   // the JSON the client sent
```

Each `RebuiltRequest` carries the round's messages in order, the instructions in force **at that round**, and the envelope in force at that round (the call settings, including the client's `model` and any field this proxy does not model). Settings are snapshotted when a round first appears, so a later turn that changes the prompt or a flag does not rewrite what an earlier round sent — reading round 1 answers "what did round 1 send", not "what did the last round send".

A message's content lives in its `parts`; its `wire` field holds only the *residual* the parts do not cover — a provider's own ids, statuses, annotations, and unknown fields. Nothing is stored in both places. Each part also remembers the block type it arrived as (`wireType`: `input_text`, `output_text`, or a bare chat string), so a rebuild reproduces the client's shape. An assistant turn the client echoes back stays an assistant turn with `output_text`; flattening it to `input_text` would misreport what the model was asked. Those type hints are excluded from alignment digests: the same message is the same message whichever spelling a protocol chose.

A round's request deliberately excludes the answer that round itself produced. That turn belongs to the conversation for later rounds — the client sends it back next time — but it was not part of the request, and including it would attribute the model's output to the caller.

`response.txt` is every byte the client received, and `meta.json` records the headers it received, including upstream ones such as a trace id, plus status and byte counts. The response is kept verbatim at every turn because a response is genuinely new each time: unlike a request, it is not a re-send.

The consequence is that storage grows with *new* content, not with history times turns. A 13 MB request costs its 13 MB once, at the turn that first introduced it, plus one response per turn.

`messages.jsonl` lines are either a message or an event. A message carries a monotonic `seq`, the `round` that produced it, its `role`, its `parts`, and its alignment `digest`:

```json
{"kind":"message","seq":1,"round":"20261211T114344.774","at":"2026-12-11T11:43:44+08:00","role":"assistant","parts":[{"type":"tool_call","name":"read","callId":"call_1","args":{"path":"a.go"}}],"digest":"50b61387e2f4a91c"}
```

Part types are `text`, `tool_call`, `tool_result`, `thinking`, and `image`, so the three wire protocols reduce to one vocabulary and the same message compares equal on the request side and the response side. The other line kinds record something about the journal rather than the conversation, and none of them take a `seq`: `instructions` (the system prompt changed), `settings` (a call-defining field changed — stored once instead of on every turn), `rewind`, `resync` (the dumper could not trust its state, for instance after a torn tail), and `capped`.

`rounds.jsonl` describes the request rather than the conversation. It names both the client-facing model and the provider's, because the proxy rewrites the body to the provider's name before forwarding it: recording only the rewritten one would lose what the caller asked for. `requestBytes` and `requestSha256` identify the request the client actually sent, not the rewritten one. `appended` is how many messages this round added — 0 for a replayed turn — and `assistantSeqs` names the seqs written from the response.

The `settings` payload is the request body minus the conversation fields (`input`, `messages`, `instructions`, `system`, `previous_response_id`), so it is a denylist rather than a list of known parameters. `model` is *kept*: the proxy rewrites the body's model to the provider's name before forwarding, so the client's own name is not recoverable from anywhere else, and a round cannot be reproduced without it. A gateway sees fields it has never heard of — `store`, `safety_identifier`, `service_tier`, `prompt_cache_key`, and whatever the next protocol revision adds — and dropping them would make the journal disagree with the wire. A falsy value is kept too: `"store": false` is a decision the caller made, not an absence.

Two behaviours are deliberate. The dump records the client's own bytes: the model rename and the Anthropic thinking rewrite happen *after* it starts, so the audit never attributes the proxy's edits to the user. And a dump failure is a warning, never a failed request: the audit is a side channel, so an unwritable directory is reported on stderr at most once a minute and the proxy keeps serving.

User and session ids come from request headers, so they are sanitized into a single path component: anything outside `[A-Za-z0-9._-]` becomes `_`, a leading dot is stripped, and an id that had to be rewritten (or was too long) gains a short hash suffix so two different ids cannot land in the same directory. The resolved path is verified to stay under the dump root.

#### Title-generation requests

A client that names its conversations sends a separate request for the title, through the same endpoint and with no marker of its own. Sharing a session id with the conversation, that request poisons the alignment: its first message is not part of the conversation, so the common prefix collapses to zero and every later turn re-stores the whole history — the duplication the previous section exists to prevent.

`titleGenRecognition` recognises such a request from the request itself and files it as a child session. It is **off unless configured**:

```json
"sessions": {
  "dump": {
    "titleGenRecognition": {
      "enabled": true,
      "promptMatch": {
        "mode": "any",
        "patterns": ["Create a concise title for an AI coding-assistant session"],
        "matchSystem": true,
        "matchMessages": true,
        "caseSensitive": false
      },
      "toolsMatch": {"expect": "absent", "maxCount": 0},
      "budgetMatch": {"maxTokens": 8192},
      "action": {"tag": "title-generation", "splitSession": true}
    }
  }
}
```

The conditions combine with **AND**. Each alone misfires on real traffic: a short turn also omits tools, a conversation can also contain the word "title", and a small budget can also be a deliberate client choice. Requiring all of them is what keeps an ordinary turn out of the child session.

| Field | Meaning |
|---|---|
| `promptMatch.patterns` | Substrings to find in the prompt. Substring rather than regex: a title prompt is one sentence of natural language, so a regex buys nothing and can be wrong in ways an auditor cannot see. |
| `promptMatch.mode` | `any` (default) or `all`. |
| `promptMatch.matchSystem` / `matchMessages` | Search the system prompt, the conversation text, or both (both default `true`). |
| `promptMatch.caseSensitive` | Default `false`. |
| `toolsMatch.expect` | `absent` (default) or `present`. |
| `toolsMatch.maxCount` | How many tools an `absent` rule still tolerates; default `0`. |
| `toolsMatch.names` | Tools a `present` rule requires by name. |
| `budgetMatch.maxTokens` | Largest accepted `max_tokens`/`max_output_tokens`; `0` skips the check. A request that states no budget does not match, because assuming a default would be inventing evidence. |
| `reasoningMatch.expect` | `any` (default), `present`, or `absent`. It defaults to `any` because clients enable reasoning for ordinary turns too, which makes it weaker than the other three. |
| `action.tag` | The `requestKind` recorded on the round; default `title-generation`. |
| `action.splitSession` | Default `true`. `false` records the tag but leaves the request in the conversation journal, which is useful for measuring the rule before trusting it. |

Two consequences worth knowing. `patterns` matches the client's *wording*, so a client that rephrases its title prompt stops being recognised — silently, since the configuration stays valid. Watch whether `title-gen/` keeps growing after a client upgrade; that is the symptom. The structural conditions (`toolsMatch`, `budgetMatch`) do not have this problem, so a deployment that only needs to separate the two shapes can configure those alone. And a rule that recognises nothing is rejected at startup rather than left silently ineffective: `enabled: true` requires at least `promptMatch.patterns` or a `toolsMatch`.

#### Timeline

The board also returns the window as a fixed cadence of buckets, which the Stats tab draws above the provider groups. A `provider-model` board carries `series` — one entry per bucket, oldest first — and `bucketSeconds`; the other groupings omit both, because a provider or account grouping has no single line to plot.

| Window | Bucket | Buckets (aligned) | Buckets (window inside a bucket) |
|---|---|---|---|
| `1h` | 1 minute | 60 | 61 |
| `24h` | 10 minutes | 144 | 145 |
| `7d` | 1 hour | 168 | 169 |
| `30d` | 4 hours | 180 | 181 |

The cadence is fixed per window rather than configurable: 30 days at ten minutes is 4320 points, which no phone can draw and no one reads across. Bucket starts align to the wall clock (`:00`, `:10`, `:20`), so two boards compared side by side line up.

The count is `ceil(span / size)`, so it is one more than the nominal figure whenever the window starts or ends inside a bucket. **That extra bucket is kept, not trimmed**, and it is marked `"partial": true`: the first and last buckets cover only the part of themselves inside the window, so their totals are genuinely lower than a full bucket's. The alternative — a fixed 60/144/168/180 by dropping the edge buckets — would silently discard every round recorded in those two edge slices, which is exactly the kind of quiet data loss a statistics board must not do. Summing every bucket still reproduces `totals` in both cases; the hint above the chart says when the edges are clipped.

Each bucket reports `rounds`, `tokens`, `durationMs`, `weighted` (bucket tokens ÷ bucket streaming time), `p50Rate`, `firstTokenP50`/`P95` in milliseconds, and `partial` for the two edge buckets the window clips. Summing every bucket reproduces `totals` exactly; that identity is a test, because a timeline that disagrees with the KPI cards above it is worse than no timeline.

**An empty bucket is present with zeros, never absent.** "Nothing was served between 01:10 and 03:00" and "requests were slow between 01:10 and 03:00" are different claims, and a renderer can only tell them apart if the zeros are there: the line breaks across a gap instead of drawing a false zero. A round that measured no first token — a buffered response — breaks the latency line for the same reason. Throughput is scaled to its own maximum; latency is scaled to p90 and marks readings above the axis with a triangle, because one 60-second stall would otherwise flatten every ordinary round into the baseline.

### Editor verification

Run `go test -race ./open_ai -run 'TestConfigWeb|TestDSHModels|TestDSHAPIKeyEnv|TestInspectDSH|TestAddDSH|TestInsertDSH'` for draft validation, origin protection, backups, permission preservation, conflicting saves, DSH credential-gap warnings, the preview-to-runner save (block location, edited-block writing, neighbour preservation, refusal of empty or unparsable blocks, locking, and conflict refusal), and the runner catalog comparison (declared windows, additions, name conflicts, and the abridged fragment). Run `doctest test ./open_ai/tests/config-web-sync` for the same engine end to end against a temp Cordis patch file, and `doctest test ./open_ai/tests/config-web-grok-diff` for the Grok model-run comparison (run location, near-miss table boundaries, header stripping, shared-key collisions, absent files, and the read-only guarantee). Run `go test ./stats -run 'TestAggregateUser|TestAggregateGroupsByUser|TestAggregateCountsAttributed|TestAggregateAttributed|TestAggregatePins|TestAggregateModelRowNames|TestParseGroupByAcceptsUser'` for the by-user aggregation (one row per identity across providers, the pinned `(unattributed)` row that reconciles with the round total, the `attributed` count, sessions and providers, latency and rate columns, and the refusal to plot a timeline for a per-user split). Run `go test ./stats` for the first-token wait (arrival to first token, rounded up so a sub-millisecond wait is not read as unmeasured, never negative, and excluded from percentiles when absent), the recorder (one line per event, daily rollover, queue drop, drain on close), the round and response sniffer (first/last token, reported usage over counted events, split writes, keepalive-only streams, buffered rounds without a window), and aggregation (window pruning, grouping, runner filter, malformed lines, a missing directory). Run `go test ./open_ai -run 'TestStats|TestAdminStats|TestConfigWebStats'` for attribution from the request headers, the `/_llmproxy/stats` and `/api/stats` surfaces, and the end-to-end round written by a proxied stream. Run `go test ./sessions` for the conversation dump: that a response's assistant turn and the client's echo of it produce the same alignment digest across all three protocols (and that reasoning is excluded from that digest while still being stored), that a re-sent history appends only its new tail, that a shrunk or diverged history records a `rewind` instead of deleting lines, that a `previous_response_id` continuation is treated as a pure delta, that a restarted dumper rebuilds its state from the journal and therefore does not re-dump history, that concurrent rounds of one session keep the sequence dense, that the caps apply only when configured and are unlimited by default, that hostile user and session ids stay inside the dump root, and that an unwritable root warns instead of failing. Run `go test ./open_ai -run 'TestSessionsDump'` for the same behaviour end to end through a proxied request: only the delta is written, a buffered body is parsed without a trailing newline, an Anthropic stream is captured, an upstream error records the round without inventing an assistant turn, an unlisted user and a sessionless request write nothing, dumping stays off without a config block, the client-facing model name survives the provider rewrite, and the response bytes reach the client unchanged. Run `go test ./open_ai -run 'TestSessionsDumpKeeps|TestSessionsDumpRecords|TestSessionsDumpRoundRecord|TestSessionsDumpDedupes'` for what the files contain, read as an auditor reads them: an inline image's bytes are present rather than a digest, an unknown request field such as `store: false` or `safety_identifier` reaches the settings line, the response's own id, usage, headers and bytes are recoverable from `rounds/<round>/`, the round record's byte counts match the files on disk, the image's media type is readable without parsing a data URL, and no round directory holds a second copy of the request. Run `go test ./open_ai -run 'TestSessionsRebuild'` for the reconstruction read against the real files, comparing each round structurally with the request the test itself posted: a round reports its own instructions and settings rather than a later round's, a client's `model` survives, an echoed assistant turn keeps `output_text`, a chat request keeps a bare-string content, and no round stores a request copy. Run `go test ./sessions -run 'TestRebuild|TestWholeDump'` for the reconstruction and the storage shape: a round's full request is rebuilt from the journal alone (including an image's payload and a field the proxy does not model), a rewind makes later rounds extend the shortened history, a round's request excludes the answer that same round produced, no round directory holds a request copy, the payload directory's size does not depend on history length, and each round's request is a prefix of the next — the property that makes one stored copy per message sufficient. Run `go test ./sessions -run 'TestTitleGen'` for title-generation recognition: a request matching every condition files under `title-gen/` with a `parent` and `role` in its `session.json`, a request matching only one condition stays in the conversation, `mode: all` needs every pattern, case sensitivity is opt-in, recognition off leaves the dump unchanged, `splitSession: false` tags the round without splitting, a child arriving first does not steal the root header, and repeated title requests still align incrementally inside the child. Run `go test ./open_ai -run 'TestSessionsDumpSplitsTitleGeneration|TestSessionsDumpTitleGen'` for the same through a real proxied request, plus `TestValidateSessionsConfig` for the rejections (enabled with nothing to match, an unknown mode or `expect`, a negative count, tool names on an `absent` rule). Run `go test ./open_ai -run 'TestConfigWebMounted|TestListenIsLoopback'` for the editor served by a running proxy: the `/web` redirect, the stats document at `/web/stats`, relative asset resolution, path-escape and cross-origin refusal through the prefix, the loopback gate, and a proxy whose config path is empty. Run `node --test open_ai/testdata/config_web_tree.test.mjs open_ai/testdata/config_web_url.test.mjs open_ai/testdata/stats_view.test.mjs open_ai/testdata/stats_timeline.test.mjs open_ai/testdata/stats_timeline_render.test.mjs` for grouping, search, editor URL state including the diff deep link, the Stats formatters and filter, and the timeline (bucket cadence copy, axis ladder and half-step labels, gap-breaking, clipped-peak marking, the midnight anchor, and the rendered SVG itself: isolated readings drawn as dots rather than dropped, bars ending on the gridline that names their value, and a multi-day axis labelling each tick with its date). Run `go test ./stats -run 'TestHealth'` for the health yardstick: a round exactly on the wait budget passes while one millisecond over does not, a slow emit fails while a round with no window is judged on latency alone (its rate is undefined, not low), the percentage is withheld below the coverage floor instead of being computed from a handful of rounds, a provider with zero coverage reports no figure rather than 0%, the strip orders by traffic so a provider with one slow request cannot lead it, the trailing window catches a midday degradation while the window-wide figure still looks fine, the per-bucket series aligns with the timeline, a partial budget fills its unset fields from the defaults, and a runner filter narrows the verdict along with the traffic. Run `go test ./open_ai -run 'TestStatsHealth|TestStatsBudget|TestStatsBoard'` for the same through the config and HTTP surface: absent thresholds resolve to the defaults, stated ones survive, a `waitMs` written in seconds is refused before it can reclassify a day, the board echoes the budget it judged against, and a provider with nothing measurable comes back with no percentage. Run `node --test open_ai/testdata/stats_health.test.mjs` for the strip's rendering rules: a withheld figure is a dash and never `0%`, an unjudged provider gets its own tone rather than the failure tone, the qualifier names thin coverage before it names a share, `not measured` appears instead of bare dashes, the sparkline breaks at an unmeasured bucket rather than drawing through it, and a single measured slot is kept visible instead of vanishing. Run `go test ./open_ai -run 'TestConfigWebAsset|TestConfigWebHealth|TestConfigWebStatsDocumentCarries'` for the page's plumbing: every `.mjs` beside the editor is on the asset allowlist (a missing entry 404s the module, which fails the import chain and leaves the page on "Connecting…" with nothing in the server log), the health module is embedded and exports what the panel imports, and the document carries the health card's containers. For browser regression checks, copy `docs/config.example.json` into a temporary `/tmp/llm-proxy-web-*` directory, open the editor on that copy, and run `browser-agent session run --session-id SESSION --tab-id TAB open_ai/testdata/config_web.browser.js` in its content tab. The script refuses non-temporary configs and checks the provider tree, variant-only edits, search expansion, scoped creation, form round-trips, invalid drafts, modalities, inheritance, preview, save, and reload. Check desktop and narrow mobile layouts separately.
