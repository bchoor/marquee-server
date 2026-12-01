# Plugins

A plugin adds a content source to Marquee: its sign-in, its catalog, and where
the player gets each stream and licence. marquee-server is the **host**. A
plugin runs as its **own HTTP service**, in any language, and the host passes
the app's calls through to it.

- **Not in the host.** No provider code is built into marquee-server; a plugin is
  configured by URL. Private plugins stay private.
- **No DRM handling.** A plugin hands the player a manifest URL and a licence
  URL. The TV's own Widevine decrypts. Plugins never extract or hold content keys.
- **Off by default.** With `MARQUEE_PLUGINS` unset every plugin route answers 404
  (`/plugins` answers an empty list) and nothing else changes.

A working reference plugin with no account behind it lives in
[`examples/plugin-example`](../examples/plugin-example/main.go). Start there.

## Wiring

| Variable | Meaning |
|---|---|
| `MARQUEE_PLUGINS` | `id=url,id=url`. `id` is lower-case letters, digits and dashes, and must equal the plugin's manifest `id`. |
| `MARQUEE_PLUGIN_TOKEN` | Optional shared secret. The host sends it on every call as `X-Marquee-Plugin-Token`; a plugin should refuse calls without it. |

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
 "resume_s":0,"live":false}
```

`drm` is null for clear streams. `headers` are sent with every manifest and
segment request.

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
| `GET /settings/page` | Optional HTML page of the plugin's own (`settings_page: true`), for richer settings such as a curated list of shows. The admin page opens it through the host. |

## Fitting existing add-ons

The contract is meant to wrap existing add-ons, such as Kodi video add-ons, in a
bridge plugin with no host change. Their sign-in maps to `device_code` or
`password`, their listings to paged `catalog` calls, their playback to `stream`
(manifest + licence URL + headers), and live channels to `live`.
