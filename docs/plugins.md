# Plugins

A plugin adds a content source to Marquee: its sign-in, its catalog, and where
the player gets each stream and licence. marquee-server is the **host**. A
plugin is either a **WebAssembly module** the host runs in its own process
(Go or Rust, sandboxed, installed from the admin page), or its **own HTTP
service**, in any language. Both answer the same contract, and the host passes
the app's calls through to them.

- **Not in the host.** No provider code is built into marquee-server; a plugin is
  installed by URL, upload or file path. Private plugins stay private.
- **No DRM handling.** A plugin hands the player a manifest URL and a licence
  URL. The TV's own Widevine decrypts. Plugins never extract or hold content keys.
- **Off by default.** With `MARQUEE_PLUGINS` unset every plugin route answers 404
  (`/plugins` answers an empty list) and nothing else changes.

A working reference plugin with no account behind it lives in
[`examples/plugin-example`](../examples/plugin-example/main.go). Start there.

## Wiring

| Variable | Meaning |
|---|---|
| `MARQUEE_PLUGINS` | `id=url,id=url`. `id` is lower-case letters, digits and dashes, and must equal the plugin's manifest `id`. A `file:///….wasm` path or an `https://….wasm` URL installs a WebAssembly plugin (a file is installed again when it changes; a URL once, then updated from the admin page). Any other `http(s)` URL is an HTTP plugin's base URL. |
| `MARQUEE_PLUGIN_TOKEN` | Optional shared secret. The host sends it on every call to an HTTP plugin as `X-Marquee-Plugin-Token`; a plugin should refuse calls without it. |
| `MARQUEE_PLUGIN_FETCH_TOKEN` | Optional bearer token for downloading `.wasm` files from GitHub (private release assets). Sent to GitHub hosts only. |
| `MARQUEE_PLUGIN_<ID>__<SECRET>` | A WebAssembly plugin's secret (see below): id and secret upper-cased, `-` as `_`, joined by a **double** underscore, e.g. `MARQUEE_PLUGIN_EXAMPLE__API_KEY`. Wins over a value typed on the admin page. |

The host reads each manifest at start and every 5 minutes, and once more before
refusing a call to a plugin it thinks is down.

## Host routes (what the app calls)

| Route | Does |
|---|---|
| `GET /plugins` | `{"api":1,"plugins":[{"id","up","error","manifest","checked"}]}` |
| `ANY /plugins/{id}/{op}/{rest...}` | Passed to the plugin as `{op}/{rest...}` with the same method, query and body. `op` is one of `manifest`, `signin`, `catalog`, `stream`, `license`, `settings`; anything else is 404 at the host. |
| `GET /plugins/{id}/stremio/manifest.json` (and `catalog/`, `meta/`, `stream/`) | The plugin as a Stremio add-on, built by the host from the contract below, so the app reuses its rows, title page and sources. Ids are `{id}:{item}`; an episode is `{id}:{series}:{season}:{episode}`. The stream carries `manifestType` and a `drm` object (`type`, `licenseUrl`, `licenseHeaders`) the player hands to its DRM session. An episode card in a row (Up next) stands for its series, with the episode's picture and `S{n} E{n}` name, `posterShape` `landscape` and the episode in `behaviorHints.defaultVideoId`. |

The host sends the plugin `X-Marquee-Client` (the TV's name) and
`X-Marquee-Profile` (the app profile, when the app sends one). It never forwards
the server token. It logs plugin id, operation, host and status only: plugin
paths and queries can carry tokens and stream URLs, so they are never logged.
Errors from the host are JSON `{"error": "..."}`: 404 for an unknown plugin or
operation, 502 when the plugin is down or unreachable.

## Plugin contract (what a plugin answers)

All bodies are JSON unless noted. `api` is 1.

### `GET /manifest`

```json
{"id":"example","name":"Example","version":"1.0.0","api":1,
 "capabilities":["signin","catalog","stream","license","settings"],
 "signin":["device_code","password"],
 "live":false,
 "settings_page":true}
```

`capabilities` lists the operations the plugin answers. `signin` lists the
methods it supports. `live` is true when it has live channels.

### Sign-in: `signin`

| Call | Answer |
|---|---|
| `GET /signin` | `{"signed_in":true,"account":"name shown to the user"}` |
| `POST /signin/start` | Device code: `{"method":"device_code","code":"ABC123","url":"https://provider/activate","interval_s":5,"expires_s":600}` |
| `POST /signin/poll` | `{"state":"pending"}`, `"done"` or `"expired"`. The app polls every `interval_s`. |
| `POST /signin/password` | Body `{"username","password"}`, answer as `GET /signin`. Only when the manifest lists `password`. |
| `DELETE /signin` | Signs out. |

The plugin stores its own tokens and refreshes them. The host and the app never
see provider tokens.

### Catalog: `catalog`

Every list is paged with `offset` and `limit` and answers `total` when known.

| Call | Answer |
|---|---|
| `GET /catalog/rows` | `{"rows":[{"id","title","items":[Item]}]}`: the plugin's home rows, which may differ per `X-Marquee-Profile`. |
| `GET /catalog/rows/{row}` | `{"items":[Item],"total","offset"}`: one row, paged. |
| `GET /catalog/series/{id}` | `{"series":Item,"seasons":[{"number","title","episodes"}]}` |
| `GET /catalog/series/{id}/season/{n}` | `{"items":[Item],"total","offset"}`: episodes in order. |
| `GET /catalog/item/{id}` | `Item` |
| `GET /catalog/search?q=` | `{"items":[Item]}` |
| `GET /catalog/live` | `{"items":[Item]}` with `type` `live`, when `live` is true. |

`Item`:

```json
{"id":"provider id","type":"movie|series|episode|live","title":"...","description":"...",
 "year":2024,"poster":"2:3 URL","backdrop":"16:9 URL","still":"episode 16:9 URL",
 "series_id":"...","season":1,"episode":3,"duration_s":1409,"air_date":"2026-12-01",
 "ids":{"tmdb":97257,"imdb":"tt..."}}
```

Image URLs must load without a token, because the TV fetches them directly.
`ids` lets the app merge a title with what it already knows.

### Stream: `stream`

`GET /stream/{id}`:

```json
{"manifest_url":"https://...mpd","manifest_type":"dash|hls",
 "headers":{"User-Agent":"..."},
 "drm":{"type":"widevine","license_url":"https://...","license_headers":{}},
 "subtitles":[{"url":"https://...vtt","lang":"en","label":"English"}],
 "scrub":{"kind":"images","url":"https://.../thumb?s={s}","every":10},
 "resume_s":0,"live":false}
```

`drm` is null for clear streams. `headers` are sent with every manifest and
segment request. `subtitles` is optional: side-loaded WebVTT files for a
stream whose manifest carries no text tracks. The host passes them on as the
Stremio stream's `subtitles`, and never logs their URLs.

`scrub` is optional: how the app makes scrub-bar pictures when it cannot read
the stream itself (an encrypted one, for example). With none, the app reads the
stream's keyframes. `kind` names the way; `images` means `url` gives one JPEG
for the second put in place of `{s}`, a new picture every `every` seconds, with
no token. The host passes it on as the Stremio stream's `scrub` and never logs
the link. The app skips a `kind` it does not know and makes no pictures.

Optional, `POST /stream/progress` with
`{"series","season","episode","ms","duration_ms"}`: the app reports where an
episode of the plugin was left when the player closes, and `ms` equal to
`duration_ms` when it finished. A plugin that keeps its own Up next uses it;
one that doesn't answers 404, which the app ignores.

### Licence: `license`

`license_url` may point at the provider directly, or back through the host at
`/plugins/{id}/license/{item}` when the provider needs the challenge wrapped or
signed. Either way the player POSTs the raw Widevine challenge and expects the
raw licence back. `POST /license/{id}`: body is the challenge bytes, answer is
the licence bytes. A plugin that always uses the provider's URL may answer 501.

### Settings: `settings`

| Call | Answer |
|---|---|
| `GET /settings` | `{"fields":[{"id","label","type":"text|secret|bool|list","value"}]}`, simple fields the admin page draws. |
| `PUT /settings` | Body `{"<id>": value}`. Answer `{"saved":true}`. |
| `GET /settings/page` | Optional HTML page of the plugin's own (`settings_page: true`), for richer settings such as a curated list of shows. The admin page opens it through the host. Every plugin answer gets `Content-Security-Policy: sandbox allow-scripts allow-forms` and loses `Set-Cookie`, so the page runs on an opaque origin; it calls its own routes with relative URLs, and `/admin/` refuses it. |

## WebAssembly plugins

A WebAssembly plugin is one `.wasm` file. It runs inside marquee-server on
[wazero](https://wazero.io) (through the [Extism](https://extism.org) SDK) with
no disk, no environment, no sockets: it reaches the world only through the
host functions below. Think of it as a game cartridge: the console decides
what it can touch.

### Exports

| Export | Does |
|---|---|
| `manifest` | Answers `GET /manifest`. Called once with every host function refused, before the plugin is approved. |
| `handle` | Every other call. Input is the request as JSON: `{"method","op","path","query","profile","client","headers","body_b64"}`; output `{"status","headers","body_b64"}`. `op` and `path` are the HTTP route split at its first `/`, so the contract above is unchanged. |
| `tick` | Optional. Called every `tick_s` seconds (at least 60) for background work such as a token refresh. |

The Go kit, [`sdk/plugin`](../sdk/plugin), turns these into a normal
`http.Handler`: a plugin keeps its net/http handlers. See
[`examples/plugin-example`](../examples/plugin-example) (`wasm.go`). Build:

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o example.wasm ./examples/plugin-example
```

### Manifest additions

```json
{"allowed_hosts":["api.example.com","*.cdn.example.com"],
 "secrets":[{"id":"api_key","label":"API key","optional":true}],
 "tick_s":1800,
 "limits":{"memory_mb":64,"call_s":30}}
```

`allowed_hosts` are the only hosts `mq_http` reaches (`*.` matches any
sub-domain; names only, never addresses). `secrets` are the only names `mq_secret` answers: lower-case words joined by single `-` or `_`, and no two may differ only by `-` versus `_`. `limits` are
clamped to the host's ceilings (128 MB, 60 s); defaults 64 MB, 30 s. At most 4 instances of a plugin run at once; more calls wait. A call that
runs out of memory or time answers `502 {"error":"plugin failed"}` and the
instance is thrown away; other plugins are unaffected.

### Host functions

All in the `extism:host/user` namespace; each takes and returns one memory block.

| Function | In → out | Limits |
|---|---|---|
| `mq_http` | `{"method","url","headers","body_b64"}` → `{"status","headers","body_b64"}` or `{"error"}` | `https` only, host in `allowed_hosts` (redirects too), 20 MB answer, 30 s. Leaves from the server. |
| `mq_kv_get` / `mq_kv_set` / `mq_kv_delete` / `mq_kv_list` | key → value; `{"key","value"}` (value base64); key; prefix → `["key",…]` | Key 1–256 bytes, value 1 MB, 50 MB a plugin. Kept in `<data>/plugins/<id>/kv.json`, mode 600. Per-profile data is a key convention: `p/<profile>/…`. |
| `mq_secret` | id → value (empty when unset or not declared) | Environment first, then the admin page. |
| `mq_log` | `{"level","msg"}` | Every URL in `msg` is cut to its host; lines over 2 KB are cut. Never log tokens. |

### Installing

On the admin page, Settings → Plugins: give a URL or a `file://` path, or
upload a file. The host reads the manifest and shows what the plugin wants to
reach and read; Install makes it live with no restart. Update fetches the source
again; a version that asks for a host or secret not granted before needs a
second confirm, and so does an install from a different source than the installed version, or one that takes over the store and secrets a removed plugin with the same id left. The version before is kept for one-step rollback. Turning a
plugin off makes its routes answer 404. Compiled code is cached in
`<data>/plugins/.cache`, so a restart loads plugins quickly.

| Admin route | Does |
|---|---|
| `GET /admin/plugins` | `{"installed":[Entry],"plugins":[Status]}` |
| `POST /admin/plugins/check` | `{"source"}`, or the file as the body (`Content-Type: application/wasm`). Answers `{"staged","sha256","manifest","update_of","new_hosts","new_secrets","warnings"}`. |
| `POST /admin/plugins/install` | `{"staged","source","confirm_new"}`. 409 when an update asks for more, or `warnings` is not empty, and `confirm_new` is false. |
| `POST /admin/plugins/{id}/check` | Fetches the installed source again (an update). |
| `POST /admin/plugins/{id}/rollback` | Back to the version before. |
| `PUT /admin/plugins/{id}/enabled` | `{"enabled":bool}` |
| `DELETE /admin/plugins/{id}` | Removes the file; `?data=drop` also deletes its store and secrets. |
| `GET /admin/plugins/{id}/secrets`, `PUT …/secrets/{name}` | Which secrets are set and from where (never values); `{"value"}` sets one. |

A plugin may map each Marquee profile to a profile of its own account: the
host passes `profile`, and the plugin keeps the mapping in its store.

## Fitting existing add-ons

The contract is meant to wrap existing add-ons, such as Kodi video add-ons, in a
bridge plugin with no host change. Their sign-in maps to `device_code` or
`password`, their listings to paged `catalog` calls, their playback to `stream`
(manifest + licence URL + headers), and live channels to `live`.
