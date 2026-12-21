# Changelog

## Unreleased

## 0.1.10

`fxtwitter` user timeline reads (`posts`) now query FxTwitter's `with_replies=true` (`UserRepliesTimeline`) upstream endpoint consistently—filtering replies locally when `--with-replies` is not set—to avoid upstream HTTP 500 failures on FxTwitter's guest `UserTweets` path, and automatically warm cold handles via `id:<rest_id>` / v1 profile fallback on cache-miss 404/5xx responses.

## 0.1.9

Public reads (`user`, `posts`, `tweet`, `article`, `followers`, `following`, `search`, and `likes` with a screen name) now dispatch through an extensible provider router (`internal/provider`) with per-operation capability negotiation, lazy provider initialization, and provider-namespaced pagination cursors (`<provider>:<cursor>`), keeping the CLI and `twitter mcp` command/tool surface unchanged.

Built-in `fxtwitter` API v2 provider (`https://api.fxtwitter.com`, configurable via `TWITTER_FXTWITTER_URL` or `public.endpoints.fxtwitter` in `config.yaml`) automatically backs up `user`, `posts` (including `--with-replies` and `--since`/`--until` with pinned-post guard), `tweet` (`Relevance` and `Recency` conversation threads), `article` (shared DraftJS block-to-Markdown renderer), `followers`, and `following` whenever `x` has zero pooled accounts or all pooled accounts fail/rate-limit, while keeping the `primary` account strictly isolated.

`TWITTER_PUBLIC_PROVIDERS` and `config.yaml` (`public.providers` and per-operation `public.operations`) configure provider order (default `x,fxtwitter`; set `fxtwitter,x` to offload timelines/profiles first and preserve pooled X quota for `search`, or `x` to disable external public sources). Explicit `--as` / `as` overrides and identity-bound commands always stay pinned to X. List `pagination` metadata now includes `provider`.

## 0.1.8

`twitter mcp`'s `home` tool now accepts `tab` and `feed` as aliases for `type` (`for-you` or `following`, rejecting conflicting values with `invalid_input`) and clarifies in MCP discovery metadata that `home` serves the home feed timeline (there is no separate `feed` tool).

Read-only HTTP `GET` calls and read-only GraphQL `POST` queries (`HomeTimeline`, `HomeLatestTimeline`, `Bookmarks`, `SearchTimeline`, `Followers`, `Following`, `Viewer`) now perform a single context-aware retry (`175ms` backoff, rewinding JSON request bodies) on transient transport drops (`EOF`, `ErrUnexpectedEOF`, connection reset, broken pipe, closed connection, HTTP/2 `GOAWAY`), while write mutations never retry on `EOF`.

`search` (`SearchTimeline`) in automatic pool mode now tracks tried accounts per request with clock-consistent `AcquireAt`, records the 24-hour `SearchTimeline` cooldown on every gated pooled account (including single-account pools and the final account when all fail), and fails over transparently within the same call when any healthy pooled account remains, without failing over when `as` is explicitly set.

## 0.1.7

`posts --with-replies` (and `posts` with `with_replies: true` in `twitter mcp`) now queries `UserRepliesTimeline` instead of the retired `UserTweetsAndReplies` GraphQL operation.

`X-Client-Transaction-Id` setup now resolves X's Vite `x-web` module graph alongside legacy `ondemand.s` bundles, ignores non-`<svg>` `loading-x-anim-*` wrapper nodes, and caches the initialized transaction generator in-process for 45 minutes so `twitter mcp` tool calls do not re-fetch `/explore` on every request.

404 query-ID refresh skips already-invalidated stale IDs returned by `twitter-openapi` and falls back to `pro.x.com` client bundles without permanently disabling future rescans after an empty scan.

`twitter mcp`'s `tweet` tool (and `twitter --compact tweet`) accepts `compact` to emit compact `focal`, `ancestors`, and `replies` summaries.

## 0.1.6

Per-operation GraphQL pipeline gates (`DenySuspendedUsers` / `ProductDisabled`) now cool a pooled sub-account for 24 hours on that single operation (`SearchTimeline`) instead of setting `auth_blocked_until`, keeping read-only sub-accounts active in rotation for `user`, `posts`, `tweet`, `followers`, `following`, and `likes`.

## 0.1.5

`twitter mcp` serves the Model Context Protocol over stdio (newline-delimited and `Content-Length` JSON-RPC 2.0), exposing the public-read and reversible-write tools plus the `twitter://skill` resource while keeping diagnostic logs on stderr.

## 0.1.4

`twitter skill` prints the agent guide for this binary. `SKILL.md` tells an agent to run that command, and carries the same guide when the installed binary is older.

## 0.1.3

`install.sh` downloads a GitHub Release binary, checks `SHA256SUMS`, and writes `~/.local/bin/twitter`. Pass a tag to pin one release.

`twitter tweet` keeps reply links that the GraphQL payload already contained: `inReplyToStatusId`, `inReplyToUserId`, `conversationId`, `quotedStatusId`, and `selfThreadId`. Its JSON data is `focal`, `ancestors`, and `replies` instead of one flat list. An unknown post id is `not_found`. Tweet detail also follows a `ShowMoreThreads` cursor after the bottom cursor ends. `posts --with-replies` uses `UserTweetsAndReplies`.

## 0.1.2

`~/.twitter-use/accounts.json` replaces the text pool file. Each account has `auth_token`, `ct0`, an optional `alias`, at most one `primary`, and `pool`. A primary defaults to staying out of public rotation. Other accounts default to the pool. Legacy `accounts.txt` still loads when the JSON file is absent, and every line stays pool-only.

`twitter --as <alias|label>` uses that account for one command and does not rotate or edit the file. Identity commands use `TWITTER_AUTH_TOKEN` and `TWITTER_CT0` when both are set, otherwise the primary account, otherwise a browser login. Public reads still rotate only through pooled accounts.

## 0.1.1

Public reads honor `TWITTER_PROXY` and the standard proxy environment. An empty `TWITTER_PROXY` forces a direct connection. Invalid proxy URLs fail instead of falling through. Bootstrap requests drop credential headers when a redirect leaves HTTPS `x.com` or `twitter.com`. API errors redact known login and cookie values.

## 0.1.0

First public release. A `v*` tag publishes static binaries for Linux and macOS on amd64 and arm64.

Public reads: `search`, `user`, `posts`, `tweet`, `article`, `followers`, `following`, and `likes` when a screen name is given. These use `~/.twitter-use/accounts.txt` when that file exists.

Identity commands: `whoami`, `home`, `bookmarks`, `likes` without a screen name, and the reversible writes `like`, `unlike`, `bookmark`, `unbookmark`, `retweet`, `unretweet`, `follow`, `unfollow`.

Posting, replies, quotes, deletes, and list timelines are not part of this surface. `-n` above 500 fails. List results include `pagination.stop` and `pagination.nextCursor`. Non-terminal stdout defaults to JSON.
