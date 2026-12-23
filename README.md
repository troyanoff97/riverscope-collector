# RiverScope · Collector

[![Go checks](https://github.com/troyanoff97/riverscope-collector/actions/workflows/ci.yml/badge.svg)](https://github.com/troyanoff97/riverscope-collector/actions/workflows/ci.yml)
[**Ask RiverScope**](https://troyanoff97.github.io/riverscope-engine/#live/kick) · [Index freshness](https://riverscope-collector.onrender.com/v1/index) · [Scheduled imports](https://github.com/troyanoff97/riverscope-collector/actions/workflows/refresh.yml) · [Python engine](https://github.com/troyanoff97/riverscope-engine) · [Service health](https://riverscope-collector.onrender.com/healthz) · [YouTube sample](https://riverscope-collector.onrender.com/v1/live/youtube?topic=poker) · [Benchmark record](reports/loopback.json)

RiverScope pairs an offline library of game data with a viewer for current broadcasts. This Go service downloads licensed archives, verifies their contents against a supplied checksum and serves short-lived discovery results from YouTube and KICK.

[![RiverScope pipeline with import totals and a measured loopback load test](docs/pipeline.png)](https://troyanoff97.github.io/riverscope-engine/#pipeline)

The public deployment lists [live KICK streams](https://troyanoff97.github.io/riverscope-engine/#live/kick) and recent YouTube uploads for poker, CS2 and [casino industry coverage](https://troyanoff97.github.io/riverscope-engine/#live/youtube/casino). The collector uses application credentials for KICK and the YouTube Data API to check broadcasts alongside channel feeds. The [pipeline viewer](https://troyanoff97.github.io/riverscope-engine/#pipeline) replays a recorded interruption, a rate limit and recovery of the same file.

```mermaid
flowchart LR
    A[Licensed archive] --> B[Resumable fetch]
    B --> C[File + SHA-256 manifest]
    C --> D[Python engine]
    E[YouTube · KICK] --> F[Separate caches by source]
    F --> G[Web viewer]
    F -->|Temporary metadata index| D
    D --> G
```

## Run locally

Use Go 1.24 or later. The collector uses the Go standard library and requires no database.

```sh
go build -o collector ./cmd/collector
./collector serve
```

From another terminal, try an actual public feed. These two requests work without platform keys when YouTube's channel feeds are available.

```sh
curl -fsS http://localhost:8080/healthz
curl -fsS 'http://localhost:8080/v1/live/youtube?topic=poker'
```

## Reproduce an archive import

This example fetches [Kenney's Casino Audio](https://opengameart.org/content/54-casino-sound-effects-cards-dice-chips) under [CC0](https://creativecommons.org/publicdomain/zero/1.0/). The archive contains 54 OGG effects for cards, dice and chips. The [recorded manifest](reports/casino-audio.zip.json) pins the exact 876,839 bytes used in this example.

```sh
./collector fetch \
  -url https://opengameart.org/sites/default/files/kenney_casino-audio.zip \
  -source 'Kenney / OpenGameArt CC0' \
  -out data/casino-audio.zip \
  -sha256 f36250766ac5bc378c13708ddf12a23a8e54a3251f8d482c7536e51b5dbafa18
unzip -t data/casino-audio.zip
```

The CLI streams to disk, writes a small checkpoint, then calculates SHA-256 over the complete file. Rerun the same command after an interruption. If the source supplies a strong ETag or Last-Modified date, the next attempt requests the remaining bytes with `Range` and `If-Range`. A full response restarts the file. A mismatched validator or byte range invalidates the checkpoint.

- Network failures, HTTP 408, 429 and 5xx trigger up to five total attempts. The minimum waits are 1, 2, 4 and 8 seconds. The CLI respects longer retry headers and stops if the server requests more than five minutes.
- A failed digest check leaves the previous completed file intact. Without `-sha256`, the digest identifies what arrived. Supply a trusted hash to verify the download.
- Success writes `FILE.json` and prints one manifest to stdout. It includes `source`, `url`, the basename in `path`, `sha256`, `bytes` and a UTC `fetched_at`. Diagnostics go to stderr as JSON.
- Use one writer per destination and only public URLs. Manifest URLs are unredacted. Never pass credentials, signed links or access tokens. The HTTP service cannot initiate arbitrary downloads.

## Source health

[Inspect the live status](https://riverscope-collector.onrender.com/v1/status) or run `curl -fsS http://127.0.0.1:8080/v1/status`. The public service lists only `youtube` and `kick`. The endpoint reads an in-memory snapshot for each enabled provider without acquiring a refresh slot or spending upstream quota.

Each entry reports its mode (API or Atom), state, last successful refresh time, most recent topic and a bounded error label when applicable. A source in `backoff` reports a UTC `retry_at`. Once that time passes it can retry on demand. A successful refresh clears the error. The last success belongs to the provider and can precede a failed request on a different topic. Restarting the process resets these observations. `idle` means no refresh has been observed yet. `not_configured` indicates missing application credentials.

## Live discovery

`GET /v1/live/{source}?topic={topic}` accepts the fixed topics `poker`, `cs2` and `casino`. Each response contains one provider, its mode, a UTC fetch time and an array of cards. Treat remote titles, channel names and descriptions as untrusted plain text.

| Source | Selection | Refresh interval | Server credentials |
| --- | --- | --- | --- |
| KICK | Current streams by category ID | 90 seconds | `KICK_CLIENT_ID`, `KICK_CLIENT_SECRET` |
| YouTube | Live searches plus public channel videos | Discovery 1 hour, status 5 minutes | `YOUTUBE_API_KEY` |
| YouTube without a key | Recent [PokerStars](https://www.youtube.com/channel/UCGWkDcYbDKP9r--ym28YwAQ), [ESL Counter-Strike](https://www.youtube.com/channel/UCPq2ETz4aAGo2Z-8JisDPIA) and [Inside Asian Gaming](https://www.youtube.com/channel/UCtECIaiIEYDEPJ4-cJyXekg) | 15 minutes | None |

The intervals are cache lifetimes. Requests refresh entries on demand. Casino results are labeled 18+ in every mode. Atom items can include future events and never claim live status. When API checks fail but a public channel feed is available, the response includes `mode: atom` and a `fallback` label (`quota`, `auth` or `upstream`). Channel-specific failures leave other topics available.

A synthetic response illustrates the shape of a card.

```json
{
  "source": "kick",
  "mode": "streams",
  "fetched_at": "2026-01-01T12:00:00Z",
  "items": [
    {
      "title": "Example stream",
      "channel": "Example",
      "url": "https://kick.com/example",
      "thumbnail": "",
      "language": "en",
      "started_at": "2026-01-01T11:30:00Z",
      "live": true
    }
  ]
}
```

Public modes are `streams`, `search` and `atom`. Only positive live signals set `live: true`. Atom lists uploads and has no reliable live status. When a provider flags mature material, the item additionally includes `mature: true`. Missing labels do not certify suitability. Keep age and region restrictions in place and direct viewers to the original platform.

Optional fields support temporary local search in the [Python engine](https://github.com/troyanoff97/riverscope-engine). The engine can index the metadata by provider and return evidence with a link to the original channel or video. RiverScope downloads no video, audio or chat from YouTube or KICK.

| Source | Optional fields |
| --- | --- |
| [KICK v2](https://api.kick.com/swagger/doc.json) | `language` from `language_code` and `started_at` for the current stream |
| YouTube [channel feeds](https://developers.google.com/youtube/v3/guides/push_notifications) and [search results](https://developers.google.com/youtube/v3/docs/search) | `published_at` and `description` containing up to the first 2,000 Unicode code points of the publisher's description |

All times use RFC 3339 in UTC. Missing or unparseable dates are omitted. `fetched_at` tells you when the collector refreshed the feed. A description is publisher metadata and provides no transcript of the recording.

| Status | Meaning |
| --- | --- |
| 200 | A valid feed. The array can be empty. |
| 400 / 404 | Invalid query or unknown source. |
| 403 / 405 | Origin denied or method unsupported. |
| 502 / 504 | Provider failure, unexpected schema or timeout. |
| 503 | `not_configured`, `rate_limited` or `busy`. |

### Isolation and quotas

Each provider has a separate gate and backoff clock. Concurrent requests for the same feed share a successful refresh. KICK follows up to two cursor pages per request, removes repeated links and returns up to 24 items. This is a sample of a moving directory. With an API key, interactive requests use [search.list](https://developers.google.com/youtube/data/reference/rest/v3/search/list) with `eventType=live` and cache candidate IDs for one hour per topic. A single [videos.list](https://developers.google.com/youtube/data/reference/rest/v3/videos/list) call checks these and current uploads. Only public videos marked live with an actual start and no end can appear as broadcasts. Outside curated channels a topic term must appear in the title, channel or description. The collector skips explicit rerun and rebroadcast labels. A live channel may still play recorded material. The hourly discovery run and interactive requests use a single topic term, sorted by viewer count with YouTube’s default moderate SafeSearch. Casino results always require age confirmation in the site and RAG. Other topics use the [YouTube age rating](https://developers.google.com/youtube/data/reference/rest/v3/videos#contentDetails.contentRating.ytRating) when available. The intermediate refresh rechecks channel uploads and cached IDs. The local search limit is 90 requests per Pacific day, leaving room under the [default project quota](https://developers.google.com/youtube/data/determine_quota_cost). The local counter resets on restart and is independent on each replica. Configure project quotas before scaling.

The service accepts up to 128 simultaneous feed requests. Provider responses must fit within 2 MiB. The server enforces a ten-second request budget, blocks upstream redirects and logs the provider, topic and status without OAuth payloads or remote error bodies.

### Source boundaries

Keep the UI grouped by provider with clear attribution and direct links. The archive pipeline is independent of platform feeds. Live metadata, video bytes and derived embeddings do not enter its long-term storage. Use your own authorized application credentials and publish a privacy notice for your deployment.

- [KICK setup](https://github.com/KickEngineering/KickDevDocs/blob/main/getting-started/kick-apps-setup.md), [public API schema](https://api.kick.com/swagger/doc.json) and [developer agreement](https://dev.kick.com/terms-of-service)
- [YouTube search](https://developers.google.com/youtube/data/docs/search/list), [channel feeds](https://developers.google.com/youtube/data/guides/push_notifications) and [developer policies](https://developers.google.com/youtube/terms/developer-policies)

### Optional local Twitch client

The public service returns HTTP 404 (`unknown_source`) for `/v1/live/twitch`. To test the client on a workstation, supply `TWITCH_CLIENT_ID` and `TWITCH_CLIENT_SECRET` in your environment and start the binary with both flags.

```sh
RIVERSCOPE_LOOPBACK=1 RIVERSCOPE_ENABLE_TWITCH=1 ./collector serve
```

This binds to `127.0.0.1` and adds Twitch to `/v1/status`. The local client caches streams for 90 seconds and recent clips (`&mode=clips`) for ten minutes. See [Twitch registration](https://dev.twitch.tv/docs/authentication/register-app/), [Helix limits](https://dev.twitch.tv/docs/api/guide/) and [developer agreement](https://legal.twitch.com/en/legal/developer-agreement/).

## Live speech

The [live transcript](https://troyanoff97.github.io/riverscope-engine/#speech/live) follows the synthetic English voice of [NOAA Weather Radio](https://www.weather.gov/nwr/). The hosted worker reads the direct [Bemidji WX radio feed](https://bemidjiwx.org/) and transcribes it locally with [sherpa-onnx](https://github.com/k2-fsa/sherpa-onnx) and the SHA-256-pinned English Zipformer 20M int8 model. Audio is not archived. Free instances can sleep, leaving gaps in the transcript.

- [GET /v1/radio](https://riverscope-collector.onrender.com/v1/radio) returns the current station, worker status, recent segments and optional YouTube verification. To ask about a passage, send `POST /v1/ask` with `{"domain":"radio","station":"WWG98","question":"What was said most recently?"}`. Use the station returned by the endpoint.
- [GET /v1/radio/youtube](https://riverscope-collector.onrender.com/v1/radio/youtube) requires `YOUTUBE_API_KEY`. One `videos.list` call checks three known [simulcasts](https://bemidjiwx.org/youtube-livestreams.php) for WWG98, WWF83 and WXM99. Only verified live broadcasts appear. Results expire after three minutes, failures back off for at least one minute. Update the fixed video IDs in [radio.go](cmd/collector/radio.go) when the broadcaster replaces them.

UTC timestamps approximate radio reception and can differ from YouTube playback. Automatic transcripts may contain errors. Use the [National Weather Service](https://www.weather.gov/) for forecasts and alerts.

### WPT commentary

[Ask about the poker hand](https://troyanoff97.github.io/riverscope-engine/#speech/wpt) in an archived WPT Rolling Thunder broadcast excerpt. The [engine](https://github.com/troyanoff97/riverscope-engine/blob/main/docs/speech.md) transcribes the licensed Wikimedia copy, indexes the English speech and Russian translation, and cites the original YouTube video. Questions use `domain=speech`, `recording=wpt` and `mature=true`. The live catalog remains separate.

### WildsBet viewing notes

[Ask about the casino stream](https://troyanoff97.github.io/riverscope-engine/#speech/wildsbet) with `domain=speech`, `recording=wildsbet` and `mature=true`. Seven manually written notes carry observation times in UTC and return `kind=observation`. Questions about the live start require a fresh matching CC entry and return `kind=broadcast`. Neither response is a speech transcript. See [source and attribution](https://github.com/troyanoff97/riverscope-engine/blob/main/docs/watch.md#wildsbet-example).

### Finding licensed broadcasts

`GET /v1/radio/candidates?topic=poker` also accepts `casino`. The [live monitor](https://troyanoff97.github.io/riverscope-engine/#speech/watch) checks these candidates and the main directories for separate, authorized simulcasts. It uses the shared YouTube search budget and [filters live videos by license](https://developers.google.com/youtube/data/reference/rest/v3/search/list#videoLicense). The collector caches IDs separately for six hours and rechecks live status and [`status.license`](https://developers.google.com/youtube/data/reference/rest/v3/videos#status.license) every five minutes on demand. Failed requests also observe those intervals. Results use `mode=creativeCommon`, preserve age labels and may be empty. A CC BY label alone does not authorize downloading audio from YouTube. The monitor requires an explicitly licensed Podcasting 2.0 live feed or a broadcaster permission document before connecting to an independent MP3.

## Hosted answers and scheduled indexing

In the hosted image Go is the only public listener. FastAPI builds short-lived SQLite FTS5 indexes from six feeds and retrieves up to three passages. Qwen writes a constrained answer with citations in Russian or English. The [engine](https://github.com/troyanoff97/riverscope-engine/blob/main/docs/stream-rag.md) checks every reference against retrieved evidence. Neither the question nor feed metadata is sent to a separate AI provider. The model receives no provider credentials.

The [speech archive](https://troyanoff97.github.io/riverscope-engine/#speech) searches reviewed English transcripts and Russian translations from two licensed talks. Whisper runs during the [archive build](https://github.com/troyanoff97/riverscope-engine/blob/main/docs/speech.md). Use `domain=speech` with `recording=godot` or `recording=casino` and no live provider or topic. Casino queries require `mature=true`. The response contains cited text, translations and offsets in seconds. A live directory listing supplies metadata only.

| Endpoint | Contract |
| --- | --- |
| `POST /v1/ask` | JSON question, 2–180 characters. The gateway allows up to 3 concurrent requests and 30 requests per minute per instance. |
| [GET /v1/index](https://riverscope-collector.onrender.com/v1/index) | Model readiness, last complete collection cycle, counts and timestamps for each feed. |
| [GET /v1/watch](https://riverscope-collector.onrender.com/v1/watch) | Most recent [broadcast rights scan](https://github.com/troyanoff97/riverscope-engine/blob/main/docs/watch.md) for live poker and casino feeds on KICK and YouTube. |
| `POST /v1/watch/speech` | Accepts only `{"mature":true}` or `{"mature":false}`. Returns the active stream and its rolling transcript only after age confirmation. Questions use `domain=watch`, `stream_id` and `mature=true`. |
| `POST /v1/refresh` | An empty JSON object refreshes the six feeds and wakes the asynchronous rights scanner. One refresh per minute per instance. |

```sh
curl --max-time 105 -fsS https://riverscope-collector.onrender.com/v1/ask \
  -H 'Content-Type: application/json' \
  -d '{"question":"Who is live now?","domain":"streams","provider":"kick","topic":"cs2","locale":"en"}'
```

[GitHub Actions](.github/workflows/refresh.yml) schedules a refresh every ten minutes at :09, :19, :29, :39, :49 and :59 UTC. At :09 it requests YouTube discovery for all three topics. At 00:09, 06:09, 12:09 and 18:09 UTC it also requests CC BY candidates for poker and casino, up to eight additional scheduled searches per day. Manual runs request both kinds of discovery. All searches share the same cache limits and quota.

The hosted Go process also requests discovery on startup and checks every five minutes for expired gaming searches. This uses the same one-hour and six-hour caches, including when a scheduled job runs in parallel. A restart resets the in-process counter and may use extra project quota. Other scheduled runs verify cached IDs. A background request with `X-RiverScope-Sync: 1` leaves `discovery_pending: true` when candidate IDs are missing or expired. The next discovery can still run immediately. A completed search with no matches returns an empty list without that flag.

Each [run summary](https://github.com/troyanoff97/riverscope-collector/actions/workflows/refresh.yml) reports the six feeds and waits up to 50 seconds for a fresh rights scan. It shows live, CC BY and approved counts for each provider and topic. A pending search is listed separately. A failed feed or missing fresh scan fails the job. The workflow records no stream content or questions.

The active worker also checks all six feeds every five minutes, subject to cache lifetimes. The service rebuilds its current snapshot on startup. Free instances can sleep between jobs. [GitHub can delay scheduled runs](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#schedule) or suspend schedules after 60 days of repository inactivity. Brief broadcasts can be missed.

## Deployment

The [Render blueprint](render.yaml) uses the included non-root [Docker image](Dockerfile) and probes `/healthz`. This endpoint confirms the process is reachable. The hosted worker checks upstream connectivity at startup and on refresh. Use the index endpoint to check model readiness. Set secrets in your hosting dashboard. A free Render instance can [sleep after inactivity](https://render.com/docs/free#spinning-down-on-idle).

```sh
# The default target includes the pinned Python engine, llama.cpp and Qwen weights.
docker build -t riverscope-collector .
docker run --rm -p 127.0.0.1:8080:8080 riverscope-collector
```

For the standalone Go binary use `docker build --target collector -t riverscope-go .`. The hosted build pins the Python snapshot, [llama.cpp](https://github.com/ggml-org/llama.cpp/releases/tag/b13649) and a [Q3_K_S quantization](https://huggingface.co/bartowski/Qwen2.5-0.5B-Instruct-GGUF) of [Qwen2.5-0.5B-Instruct](https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct) by SHA-256. The upstream model uses the Apache 2.0 license. No weights are checked into this repository.

The service listens on `PORT` or 8080. Set `RIVERSCOPE_LOOPBACK=1` to bind only to 127.0.0.1 when running the binary on your workstation. CORS permits the RiverScope GitHub Pages origin and local development on loopback addresses. Set `ALLOWED_ORIGIN` for one additional exact origin. CORS controls browser access. Protect public deployments with edge rate limits.

For a static site build, `./collector snapshot -out dist/feeds` writes `youtube-poker.json` and `youtube-cs2.json` directly from the two Atom feeds. Each file is replaced atomically. The command exits with an error if either source fails. Publish only current snapshots as temporary site assets, refresh regularly and expire old copies. Keep them out of Git, training corpora and offline archives.

## Verify performance and recovery

```sh
go vet ./...
go test -race -cover ./...
RIVERSCOPE_PROBE=1 go test -count=1 -run '^TestLoopback$' -v ./cmd/collector
```

The last command overwrites [reports/loopback.json](reports/loopback.json). It runs the real KICK v2 HTTP reader and decoder against a synthetic server on loopback. Each response holds 12 records in 2,254 bytes. The transport redirects every probe request to localhost. No provider quotas are consumed.

| Recorded run | Value |
| --- | ---: |
| Scheduled rate | 5,000 requests/s |
| Completed HTTP requests | 100,000 |
| Wall time | 20.00 s |
| Observed throughput | 5,000.03 requests/s |
| p95 from scheduled dispatch through decoding | 0.171 ms |
| Request failures | 0 |
| Workers | 32 |

The rate is deliberately paced. It measures local HTTP and JSON processing capacity at this target. It excludes public networks, provider authentication, database writes and browser rendering. Hardware and Go runtime details are in the report.

The separate recovery check cuts a 1 MiB transfer at byte 262,144, returns HTTP 429 on the next attempt and serves the remaining range on the third. The completed file matched the expected SHA-256 after 3.01 seconds. The regular test suite repeats this failure sequence and covers schema drift, concurrent refreshes, quota exhaustion, invalid inputs and credential redaction.

## Optional unpaced benchmark

```sh
go test -run '^$' -bench '^BenchmarkLoopbackCapacity$' -benchtime=10000x -count=3 -cpu=8 ./cmd/collector
```

This reuses the loopback fixture and decoder with 1 to 64 workers, each requesting the next page immediately. Eight workers had the highest median in this [short local run](reports/capacity.md) at 27,440 requests/s. Results varied widely between trials. This measures local HTTP and JSON processing only. The command leaves the paced report unchanged.
