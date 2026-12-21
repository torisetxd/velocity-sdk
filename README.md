# Velocity SDK (`velocitylabs.cc/sdk`)

Standalone Go SDK for multi-provider LLM streaming, context management, and agentic tool execution.

## Packages

- **`velocitylabs.cc/sdk/provider`** — Streaming LLM providers (`openai-compatible`, `openrouter`, `responses`, `copilot`, `copilot-responses`, `chatgpt`, `xai`, `crof`, `zen`, `cline`, `kimi`, `mistral` (La Plateforme with Mistral Vibe browser sign-in keys), `qwen-token-plan`, `gemini`, `vertex`, `anthropic`, `claude-agent`), capability reporting, reasoning & `reasoning_details` persistence, PNG CRC repair, image compression, model discovery, non-SSE JSON completion fallback, and speech-to-text `Transcriber`s (OpenAI-style multipart `/audio/transcriptions` with optional SSE deltas, OpenRouter's JSON transcription endpoint, and chat-model audio input via `input_audio` with a customizable prompt). Credentials/tokens are injected by the host application (`APIKey` or `TokenSource`).
- **`velocitylabs.cc/sdk/inference`** — Provider `Registry`, `Router`, `Config`, automatic provider type detection, and `NewTranscriber` (`openai`, `openrouter`, `chat`).
- **`velocitylabs.cc/sdk/context`** — Append-only `Event` log, capability-aware `RenderHistory`, token ceiling `ModelLimit`, registrable `ContextSection` internal context (only changed sections/lines are appended, so volatile context never breaks the prompt cache), and and prompt-cache-preserving `CompressConversation`, with optional `<files_to_retain>` file carry-over enabled by supplying a `FileReader` (`DirFileReader` for local disk).
- **`velocitylabs.cc/sdk/websearch`** — Parallel Search via hosted MCP. `websearch.Search(ctx, query, websearch.Options{})` works without a key at free rate limits. Set `Options.APIKey` for authenticated usage, which may be billed. Supports result count, freshness hints, token budgeting and redaction. Register `websearch.ToolDef()` with `websearch.Execute` for model tool calls.
- **`velocitylabs.cc/sdk/xsearch`** — [X profiles, posts, timelines and search](#x-search) with a reusable guest client and an optional `x_search` agent tool. No developer API key or browser required.
- **`velocitylabs.cc/sdk/webfetch`** — `web_fetch` tool: markdown-first URL fetching (`.md`, `.mdx`, `Accept: text/markdown`, then boilerplate-pruned HTML conversion with GFM tables), binary-payload notices, token-budgeted output, Cloudflare email decoding, an SSRF-safe `NewSafeClient`, a per-fetch cookie jar so challenge clearances survive the retries, an opt-in crawler-spoof ladder (Googlebot, Bingbot, GPTBot, ChatGPT-User, ClaudeBot, PerplexityBot, ...) for pages that serve a bot wall to unknown clients, and optional browser-fingerprint impersonation (`Impersonate` / `ImpersonateOnBlock`, or `ImpersonateClient` for a ready-made transport) which clears challenges a user-agent string cannot, and JavaScript interstitials (compute-and-submit forms, cookie-and-reload, timed redirects, meta refresh) cleared by running the page's inline scripts in an embedded JS engine over a minimal DOM, with no browser. Client-rendered apps (React, Ember, ...) can be rendered the same way with `RenderApps`, and an app shell that loads a data document (Swagger UI's OpenAPI spec, ...) returns that document.
- **`velocitylabs.cc/sdk/modelsdev`** — the whole models.dev catalog in one place (`Source` with TTL and disk fallback, `Parse`, `Catalog`). Every provider the site lists, with each model's display name, description, family, modalities, capability flags (`reasoning`, `tool_call`, `attachment`, ...), `Limit{Context,Output}`, `Rate`/`Tier` pricing, knowledge and release dates, and lifecycle `Status`. `Catalog.Lookup` matches `providerID` + model ID (vendor-prefixed IDs fall back to their bare form and then to any provider), with `Providers`, `Models`, `ProvidersFor`, `DisplayName`, `Names`; `Model.Cost(usage)` prices requests for providers that do not report `usage.cost` themselves (OpenRouter does, as `provider.TokenUsage.Cost`); `ProviderID(providerType, baseURL)` maps an inference provider to its catalog entry (type first, then API host).
- **`velocitylabs.cc/sdk/provider`** also ships `anthropic`, a native Messages API provider (`x-api-key` or `TokenSource` bearer auth, SSE streaming, `tool_use`/`tool_result` and image/PDF blocks, signed `thinking` and `redacted_thinking` blocks persisted as `reasoning_details` in format `anthropic-claude-v1`, top-level prompt caching with cache read/write usage, and paginated model discovery). `max_tokens` defaults to 32000 and any Messages field (`thinking`, `output_config`, `service_tier`, ...) can be set through `extra_body`.
- **`velocitylabs.cc/sdk/provider`** also ships `claude-agent`, which runs the user's own unmodified Claude Code binary in print mode as the model backend: it streams `--output-format stream-json`, replaces Claude Code's system prompt with the host's, disables every built-in tool, and publishes the host's own tools over a short-lived loopback MCP bridge (`AgentToolBridge` on the run context) so tool calls execute in the host process under the host's permissions. The host never reads Claude credentials; it asks the binary for its login state with `CheckClaudeAgent`. `WithClaudeTranscript` points the provider at a transcript file it owns: it records each turn's raw stream messages (thinking blocks and their signatures included) and resumes the conversation with `--resume` next time, seeding the file from the host's history whenever the two no longer agree. `extra_body.effort` (`low`, `medium`, `high`, `xhigh`, `max`) is passed to the binary as `--effort`; each run is a fresh session, so the host can change effort between turns freely.
- **`velocitylabs.cc/sdk/agent`** — Streamed `Runner` with `ToolExecutor` interface, pipelined tool execution, 429/5xx/empty-response retries, optional tool-round safety ceiling, and mid-run `AutoCompress` / `Steer` hooks. Every event is stamped with `OccurredAt`, and each assistant event carries a `Timing` (wall, api, reasoning, output and tools milliseconds, plus the run total on a run's last assistant event).

## Install

```sh
go get velocitylabs.cc/sdk@latest
```

## Configuration

Process-wide settings live in the root package. Call `Configure` once at startup; empty fields keep their defaults.

```go
import "velocitylabs.cc/sdk"

sdk.Configure(sdk.Settings{
	AppName:        "MyApp",              // OpenRouter X-Title (none by default)
	AppURL:         "https://myapp.dev",  // OpenRouter HTTP-Referer (none by default)
	CacheKeyPrefix: "myapp-session-",     // default "velocity-session-"
	TempPrefix:     "myapp-",             // default "velocity-"
	DebugEnv:       "MYAPP_STREAM_DEBUG", // default "VELOCITY_STREAM_DEBUG" (+ "_RAW")
	// DisableDebugEnv: true,             // ignore the debug env var entirely
	// DisableDebugFiles: true,           // never save failed request/response payloads to temp files
})
```

## Legacy Codex latency

Completed legacy Codex requests include `provider_meta.codex_latency` on the assistant event without enabling debug logs. Times are milliseconds; absent milestones are omitted. `request_bytes` is the serialized body size. `protocol` and `connection_reused` describe the HTTP connection.

- `serialize_ms`, `http_start_ms`, `request_written_ms`, `created_ms`, `first_delta_ms`, `first_tool_call_ms`, and `completed_ms` are offsets from the start of request construction, after authentication. `first_delta_type` identifies the first raw generation delta, before tool arguments are buffered. `stream_ms` spans that delta through completion.
- `connection_ms` includes pool wait and any connection setup, including `tls_ms` when observed. `upload_ms` spans headers written to request written, not acknowledgement by the server.
- `ttfb_ms` starts at HTTP dispatch; `after_write_ms` starts when the request is written. Both end at the first response byte and include network delay, not just server processing.

## Gemini Interactions API (Gemini API and Vertex AI)

```go
// Vertex AI: Credentials is a service-account JSON file (or its contents); empty means
// Application Default Credentials. Access tokens are minted and refreshed per request.
// A TokenSource or a ready-made bearer token in APIKey also works.
c, _ := inference.NewProvider(inference.Config{
	Type: "vertex", Project: "my-project", Location: "global", Credentials: "~/key.json",
	ExtraBody: map[string]any{"generation_config": map[string]any{"max_output_tokens": 262144, "thinking_level": "high"}},
})
// Gemini Developer API: Type "gemini" with an API key
```

`vertex` and `gemini` speak the stateless Interactions API: history is replayed as steps (signed `thought` steps ride in `ProviderMeta`), reasoning comes from thought summaries, and tool-call arguments stream chunk by chunk as `arguments_delta` events arrive.

`ExtraBody` is merged into the create request, so `generation_config` (`thinking_level`, `max_output_tokens`, ...), `background`, `store` and the like are set there. Interactions run with `background: true` (and the default `store: true`) unless you set `background` or `store` to false: Vertex cancels a foreground interaction the moment its connection drops, while a background one keeps running server side. That also unlocks long decode, a `max_output_tokens` above 65,536 (up to 1M tokens shared by input, thinking and output, up to 24 hours), on models that support it such as `gemini-4-argon`; others reject the budget with a 400.

A broken or silent stream (5 minutes idle, 20 for long budgets) is reattached with `last_event_id`, or replayed from the start while skipping what was already delivered, and if neither works the interaction is polled to completion. `usage` reports total billed tokens, while the context estimate excludes the input re-counted by every long-decode hop.

## X search

Reuse one `xsearch.Client` per session. Its zero value reads public X data without signing in.

```go
var x xsearch.Client
profile, err := x.Profile(ctx, "@NASA")
post, err := x.Post(ctx, "https://x.com/jack/status/20") // or "20"
recent, err := x.Timeline(ctx, "NASA", xsearch.Options{Count: 5})
hits, err := x.Search(ctx, "moon landing", xsearch.Options{Mode: xsearch.Latest})
people, err := x.Search(ctx, "Go programming language", xsearch.Options{Mode: xsearch.People})
```

- **Direct X reads**: profile, post, and timeline lookups use X’s web queries. The client discovers query IDs and flags from the public JavaScript bundles without running them. It shares the session and concurrent identical requests, and caches successful results for 30 seconds (`CacheTTL < 0` disables result caching). X can change its web client, rate-limit requests, or restrict guest timelines to a few posts.
- **Guest search**: X requires sign-in for native keyword search. A lone `from:handle` or `@handle` in people mode goes directly to X. Otherwise the query goes to Parallel’s keyless web index for up to 10 public X links; the client fetches the matching posts or profiles from X concurrently. `Results.Source` is `"parallel+x"` for these results and `"x"` for direct reads. `Latest` sorts indexed matches by post time, not a live feed. Set `DisableIndex: true` to keep queries on X only.
- **Native search**: optionally supply both `Client.AuthToken` and `Client.CSRFToken` (your session’s `auth_token` and `ct0`) in the host, never in tool arguments. Signed-in searches use X directly, with `Top`, `Latest`, or `People` and up to 20 results. Pass `Results.Cursor` back as `Options.Cursor` for another page when present. No automatic fallback sends signed-in searches to the index.

Register `xsearch.ToolDef()` with `xsearch.Execute(ctx, args, xsearch.ToolOptions{Client: &x})`. The `x_search` tool accepts `action` (`search`, `profile`, `timeline`, or `post`), `query`, and optional `mode`, `count`, and `cursor`. `ToolOptions` also supports `TokenBudget` and `Censor`.

## Web fetch

```go
out, err := webfetch.Fetch(ctx, "https://example.com/docs", webfetch.Options{
	Client: webfetch.NewSafeClient(30 * time.Second), // refuse private/loopback targets
	Spoof:  true,                                     // retry as crawlers when blocked
})
// or register the ready-made tool: webfetch.ToolDef() + webfetch.Execute(ctx, args, opts)
```

Spoofing only kicks in when the first response is a denial status (401/403/406/429/503...) or a short challenge/CAPTCHA/JS-required page. Sites that verify crawlers by reverse DNS will still refuse the spoofed identities.

A small or text-less page that carries inline scripts (or a meta refresh) is run in goja first: its scripts, `DOMContentLoaded`/`load` handlers and timers execute against a stub DOM for at most 3s, and the first navigation they attempt (form submit, `location` change, reload) is followed with the same client, identity and any `document.cookie` writes. A chain that never settles counts as blocked and moves on to the next rung, so pairing it with `ImpersonateOnBlock` gets through walls that also score the TLS handshake (Reddit, for one). Pages that load external scripts or need `fetch` are out of reach in this mode.

`RenderApps: true` handles the next tier, an app shell with next to no text of its own. Its classic and module scripts load and run in goja (esbuild rewrites ES modules to CommonJS and lowers syntax, so code-split chunks and `import()` work), `fetch`/XHR go out over the fetch's own client (so `NewSafeClient` and impersonation still apply; analytics hosts are refused), timers run on a virtual clock, and once the event loop goes idle the live DOM is serialized and converted. It is opt-in because it downloads the app's bundle and costs real CPU: a Vite + React app renders in well under a second and a large Ember app (the Terraform registry) in seconds, bounded by `RenderTimeout` (30s by default). Workers, WebSockets, canvas and layout are not emulated.

## Image generation

```go
g, _ := inference.NewImageGenerator(inference.ImageConfig{Type: "openrouter", APIKey: key})
res, err := g.GenerateImage(ctx, inference.ImageRequest{Model: "google/gemini-2.5-flash-image", Prompt: "a lighthouse at dusk"})
// res.Images[i].Data / .MIMEType; res.Usage.Cost is the provider-reported USD charge
```

`openai` targets `/images/generations` (and `/images/edits` when `Images` are supplied, e.g. `gpt-image-1`, local servers); `openrouter` uses OpenRouter's `/images` endpoint for dedicated image models and falls back to image output through `/chat/completions` for models it does not serve there. Both accept `b64_json`, data-URI and URL results.

## Speech synthesis

```go
sp, _ := inference.NewSpeaker(inference.SpeechConfig{APIKey: key}) // or APIURL of a local OpenAI-style TTS server
res, err := sp.Speak(ctx, inference.SpeechRequest{Model: "gpt-4o-mini-tts", Voice: "alloy", Input: "Hello", Format: "mp3"})
// res.Audio, res.MIMEType; provider.SpeechStreamer.StreamSpeech writes audio to an io.Writer as it arrives
```

## Transcription

```go
t, _ := inference.NewTranscriber(inference.TranscribeConfig{Type: "openrouter", APIKey: key})
res, err := t.Transcribe(ctx, inference.TranscribeRequest{Model: "openai/whisper-large-v3", Audio: wav, Format: "wav"})

t, _ = inference.NewTranscriber(inference.TranscribeConfig{
	Type:   "chat",
	Prompt: "Transcribe verbatim, keep speaker changes on new lines.",
	Chat:   &inference.Config{Type: "openrouter", APIKey: key},
})
res, err = t.Transcribe(ctx, inference.TranscribeRequest{Model: "google/gemini-2.5-flash", Audio: wav, Format: "wav"})
```

`openai` and `chat` transcribers also implement `provider.TranscribeStreamer` for incremental text deltas over a completed recording. True realtime (WebSocket) transcription is not included.
