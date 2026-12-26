# Remote sync

Cleaned session text from both machines should land in one Postgres database so it can be searched from anywhere. This note is the map. The code is the spec.

## What is stored today

`sessions_fts.body` holds the full user and assistant turns, joined as `role: text`. Snippets are built at search time in `store.SearchOptsQuery`. Tool output is dropped in `transcript.blockText` before the body is built.

Measured on this Mac on 2026-09-28: 1,006 sessions, 14.0 MB of body text, average 14 KB, max 246 KB. Titles add about 145 KB. Raw transcripts are much larger (Claude about 435 MB, Codex about 535 MB, Cursor about 66 MB) because they include tool output.

`gitleaks dir --redact --max-target-megabytes 200` on the raw trees, same day: Claude 124 findings in 32 files, Codex 270 in 31 files, Cursor 20 in 4 files. The same command on `~/.cache/sessions` reported 0. That is the bar after a cleaned reindex. A SQLite file can hide a match that the raw JSONL shows, so the raw counts are the ones that matter.

`show` does not read that body. It loads the raw transcript through `source.Adapter.Load`. A copy of the index on another machine cannot render a conversation until the turns themselves are stored. Raw files stay owned by the agent tools.

## Pipeline

1. **Collect.** `indexer.Refresh` walks Claude, Codex, Cursor, T3, and conversations stored by `sessions import`.
2. **Clean.** `internal/clean`, called from `Refresh` before `store.Upsert`.
   - Exact values come from Doppler at run time and stay in memory. Each hit becomes `[REDACTED:NAME]`.
   - Pattern hits use the gitleaks rules linked in as a Go library (`github.com/zricethezav/gitleaks/v8`). Those become `[REDACTED:RULE]`.
   - Values shorter than 8 bytes are skipped. So are `true`, `false`, `yes`, `no`, `null`, `none`, `on`, `off`, letter-only values under 16 bytes, and other values under 16 bytes whose Shannon entropy is below 3.5 (regions, short hostnames). `DOPPLER_*` names are skipped.
   - Every project and config the logged-in Doppler CLI can read is included. A full read on this Mac took about 7 seconds. If the same name has different values, the placeholder is `PROJECT/NAME`, then `PROJECT/CONFIG/NAME`.
   - If cleaning a session fails, that session is not written. An older row for it is deleted. The raw file is not modified.
   - `meta.clean_fingerprint` is a hash of the secret set plus the gitleaks rule file. A change reindexes every session. The hash is not reversible. A Doppler read that yields no usable values is an error. `SESSIONS_SECRETS_JSON` writes the prefix `v1-override:` so that index is not mistaken for a Doppler clean later.
   - Paths, cwd, branch, and model are not redacted. `show` needs the real path. Exact matching does not catch percent-encoded or re-wrapped copies of a value. Gitleaks still runs on the text it can see.
   - The index schema is version 4. An older binary refuses it, so it cannot write raw turns over cleaned ones.
3. **Verify.** `internal/clean/clean_test.go` builds fake keys at run time and checks that none of them survive. Before any upload, `gitleaks dir ~/.cache/sessions --redact --max-target-megabytes 200` must report 0 findings. A one-time canary and a weekly trufflehog scan of exported rows come later and do not block the first upload.
4. **Upload.** `sessions push` refreshes, then upserts by source and id. Each row about to be uploaded must still redact to itself; unchanged rows were checked when they were uploaded under the same clean fingerprint and are not checked again. Each row's title and card are built from the cleaned turns just before the check, so verification covers them. The row records `os.Hostname()`. A clean failure skips that session and does not delete the cloud copy. Missing previously indexed roots and discovery errors prevent deletion. A complete empty snapshot releases that machine's remote ownership. Shared source/id rows have separate machine ownership records and disappear only after the last machine releases them. A row with no owner is never deleted by a push. `SESSIONS_SECRETS_JSON` (`v1-override:`) is refused. Every row carries `owner` (`SESSIONS_OWNER`, required) and `brain` (from the brains.json map, NULL when nothing matches); an unchanged row whose tags are missing or stale gets a one-line `UPDATE` instead of a re-upload. An owner, once set, is never replaced, and an empty brain never clears a set one. Upserts, ownership writes and the schema are pipelined, and rows the machine already owns are not rewritten, so a push with nothing new takes about 16 seconds on the Mac (most of it the Doppler read), not one round trip per session. Most pushes with nothing new do not connect at all; see [Letting the database sleep](#letting-the-database-sleep).
5. **Store.** Postgres 17 on the Contabo VPS since 2026-11-24: host `pg-eu.stevmolina.com`, port 5432, database `sessions`, table `sessions`. It runs as the `sessions-db` compose stack in `/srv/stacks/sessions-db` (repo `stevmolina/srv-stacks`, branch `contabo`; its README is the runbook), with a daily `pg_dump` kept 7 days in `/srv/sessions-db/backups`. Schema is `internal/remote/schema.sql`: metadata, cleaned body, turns as jsonb, a generated `search` tsvector, and a GIN index, plus `card` and `card_updated_at` (a short summary of the chat, see the README) and `digest` (a hash of the title and card content that tells a push whether a row needs a new card; brain-mcp does not read it). No raw JSONL. `DATABASE_URL` (owner, role `sessions_owner`) and `DATABASE_URL_READONLY` (role `sessions_mcp_reader`) live in Doppler project `sessions`, configs `dev` and `prd`. `doppler.yaml` names that project. Nothing in the repo is a connection string. Until 2026-11-24 it was Neon project `sessions` (`falling-field-30105744`, database `neondb`); its URLs stay in the same configs as `NEON_DATABASE_URL` and `NEON_DATABASE_URL_READONLY`. To switch back, rename those two over the current ones; the next push on each machine sees a different database (`remote.DatabaseID`) and does a full push. brain-mcp reads the same database, so also restore `NEON_SESSIONS_DATABASE_URL` as `SESSIONS_DATABASE_URL` in Doppler `brain-mcp/prd`, copy it into its Dokploy app env and redeploy it (brain-mcp `AGENTS.md`, Running).
6. **Access.** The port is public and TLS is required: `pg_hba.conf` accepts only `hostssl` connections to database `sessions` from the three app roles, with SCRAM passwords; plain TCP and the `postgres` superuser are rejected from the network. The certificate is Let's Encrypt, so `sslmode=verify-full` works with the system roots. `sessions search --remote` and `sessions show --remote` use the read-only URL and do not refresh. Role `sessions_mcp_reader` has `SELECT` only. When a role named `brain_mcp` exists, the schema grants it `SELECT` on `sessions` too; brain-mcp filters by `owner`. `push` uses the owner URL and applies the schema.

`SESSIONS_SECRETS_JSON` points at a JSON object and replaces the Doppler fetch. `index` and `search` print a warning when it is set. Tests set it. Leave it unset for a real index.

If Doppler cannot be read, `index` and `search` stop before writing. The previous index is left as it is. Local `show` does not contact Doppler. `search --remote` and `show --remote` need `DATABASE_URL_READONLY` and do not read Doppler secrets for redaction.

A Doppler value that its own placeholder would contain (a bucket named like its project, `[REDACTED:project/NAME]`) is labelled `[REDACTED:NAME]`, or `[REDACTED:secret]` if that still contains it. Otherwise the placeholder fails the leftover check and the session is skipped on every run.

## Keeping it running

Three layers, so a stopped machine is noticed within a day instead of after weeks. On 2026-11-02 the shared copy was 19 days old: the Mac's launchd job had quietly unloaded and nothing reported it.

```mermaid
flowchart LR
  T[Turn ends in an agent] -->|hook, at most every 15 min| P[One push per machine]
  C[15 min timer] --> P
  P -->|only if something changed, or every 6h| DB[(Postgres on Contabo)]
  DB --> H[Health check on ovh, every 6h]
  H -->|only on change| S[Slack steven-inbox]
```

1. **Push when a turn ends.** `~/.agents/hooks/sessions-push.sh` runs on Claude `Stop` and `SessionEnd`, Codex `Stop`, and Cursor `stop`. It calls `sessions push --trigger`, prints `{}`, and always exits 0. The trigger writes `push.pending` in `~/.cache/sessions`, and returns if `push.lock` is held. It also returns if a push started on this machine in the last 15 minutes (`pushlock.TriggerInterval`, measured from `push.last-run`); the marker stays, and the next timer run or a later trigger serves it. Otherwise it starts `sessions push` detached (own session, output in `push.log`). `sessions push` writes the pending marker, takes an exclusive `flock` on `push.lock` (the kernel drops it if the process dies), and pushes once (`pushlock.RunAtMost` with 1). A request written before the lock is tried is never lost: either the lock is free and this run takes it, or its marker stays on disk and the next run (the timer, or a trigger after the 15 minutes) serves it. Until 2026-11-24 the holder pushed again at once for such a request, up to five times; that let hooks chain pushes back to back. `internal/pushlock` has the tests.
2. **Timer as a safety net.** `deploy/install-timer.sh` installs the 15 minute launchd job (`com.stevmolina.sessions-push`, log `~/.cache/sessions/timer.log`) or systemd user timer (`sessions-push.timer`). It re-enables a disabled job, retries `launchctl bootstrap`, and then fails unless `launchctl print` or `systemctl --user is-active` shows it loaded. Run it again any time.
3. **Heartbeat and alert.** Every push that connects to the database upserts one row in `sessions_push_heartbeats`: last attempt, last success, last error (one line, at most 200 characters, a fixed message from this program), attempt, success and failure counts, the last run's counts and duration, binary version, and OS. The read-only role can select it. `sessions health` prints the table and exits 1 if any machine is bad: its last two or more attempts failed (`consecutive_failures`; a single failure is a note, since the next push usually fixes it), it has no successful push in 24 hours (`--max-age`), or it never pushed. Skipped sessions are a note, not an alert. `--expect` (or `SESSIONS_EXPECTED_MACHINES`) adds machines that should push, so one that cannot reach the database at all, for example with Doppler signed out, still shows as `never`. With `--expect`, a machine outside the list that has not tried for 7 days is hidden, because host names drift. On ovh, `deploy/install-health-timer.sh` runs `sessions health --notify-slack C0C9S6R2NF7 --expect ...` every 6 hours (hourly until 2026-11-24). It posts to `steven-inbox` with the Claudito bot token (Doppler `claudito/prd`) only when a machine turns bad or recovers, and remembers what it announced in `~/.cache/sessions/health-alert.json`. A failed post leaves that file alone, so the next run tries again. If the check cannot read the heartbeats at all, it posts that once (and again when it can), keeping the machine states, so the alert does not go quiet when the database breaks.

### Letting the database sleep

This was written for Neon, which bills compute by the hour; the database now runs on Contabo, where idle time costs nothing, but fewer connections are still the right default. On 2026-11-24 every connection to Neon project `sessions` started failing with "Your account or project has exceeded the quota". It is on the free plan: 0.25 CU, suspended after about 5 idle minutes, about 100 CU-hours of compute a month. The database does little work, but it was awake 356 of the 576 hours of November so far, because something touched it every few minutes: each machine's 15 minute timer connected and wrote a heartbeat even when nothing changed, every agent turn started a push, and the health check read the heartbeats every hour. The quota resets on the 1st of the month. Now:

After a successful push, the local state keeps pairs of hashes for session summaries. One identifies the cleaned inputs and the summary rules. The other identifies the resulting summary. There is no title, message or summary text in this cache. When the inputs match, the client can compare the saved hash without building the summary again. If a write is needed, it builds the title and summary from the cleaned index before writing. An upload still goes through redaction verification.

Large uploads resume from committed batches. The client compares revisions and redaction fingerprints with PostgreSQL, verifies pending rows outside the write lock and commits their content and machine ownership together. Batches hold up to 100 sessions or about 4 MiB of body and turns. A larger session travels alone. Each commit restarts the 10 minute upload timeout and 11 minute process watchdog. A redaction policy change still requires rechecking all affected sessions.

A `push.incomplete` timestamp makes retries check PostgreSQL even if local files have reverted to the last successful snapshot. A retry skips completed revisions. Cleanup runs only after the full snapshot has been checked again under the lock, and verification failures still block deletions. Saving the final snapshot clears the timestamp.

1. **A push decides locally first.** After each successful push, `~/.cache/sessions/push-state.json` records what the database then holds for this machine's rows: revision, clean fingerprint, owner, brain, repo tags and ownership for every row it has or owns, the rows that failed verification and at which revision, plus the binary version, host name, owner, fingerprint, and a hash of the database host, port and name (`remote.DatabaseID`; no password, no connection). The next push refreshes the index as before, then runs the same plan as a real push against that record (`remote.PushState.Pending`). New or edited sessions, deletions and ownership releases, ownership claims, stale tags, a new binary (it may migrate the schema), a new host name, owner, clean fingerprint or database all count as changes. When nothing would be written it logs `nothing changed since the last push; no database connection` and exits without connecting. A missing, unreadable or older-format record means a normal push. The safety rules are unchanged: the real push still verifies every row it uploads, still needs `SESSIONS_OWNER`, and still never deletes after a discovery or clean failure (`AllowDelete` false makes a missing row no change).
2. **Idle machines still check in.** A machine with nothing new connects once per `remote.HeartbeatInterval` (6 hours) anyway. That connection is a full push, which writes nothing when nothing changed and repairs any drift (another machine touching a shared row), plus a heartbeat. So `sessions health`, with its 24 hour `--max-age`, still sees idle machines as alive: even with one lost heartbeat and a late timer the gap is about 12.5 hours. A push that fails before it reaches the database (a missing owner, a broken index) writes a failure heartbeat at most once per `remote.FailureHeartbeatInterval` (1 hour), so two failures in a row still alert within about two hours without keeping the database awake. After a failure was reported, the next good push writes a heartbeat even when nothing changed, so health sees the recovery at once.
3. **Hooks are debounced.** At most one triggered push per 15 minutes per machine, as above. While someone works, the database wakes at most about every 15 minutes per machine; when nobody works, every 6 hours.
4. **The health check runs every 6 hours.** Its thresholds did not change: two failures in a row, no success in 24 hours, or never pushed.

### Getting the binary onto a machine

`.github/workflows/release.yml` builds darwin and linux, arm64 and amd64, on every push to `main` (pure Go, so one runner cross-compiles), and replaces the assets on the rolling `latest` release with the binaries, `VERSION`, and the three install scripts. `deploy/install.sh` compares `VERSION` with `sessions version`, downloads only when they differ, then runs the timer installer. It needs only `gh`, which every machine already has signed in. `~/.agents/scripts/install-sessions.sh` wraps it for `install-hooks.py` and chezmoi, so a new machine, or the Fedora laptop on its next apply, gets the binary, the timer and the hooks from setup.

Pushing also needs `doppler login` on the machine. Without it every attempt fails before it can reach the database, so the machine writes no heartbeat; `--expect` is what makes it visible.

## Access

The MCP endpoint moved into Agent Brain. Connect `https://brain.mcpbox.dev/mcp` in claude.ai, Claude Code or another client and sign in there; its `search_sessions` and `show_session` tools read this same `sessions` table as the `brain_mcp` role and filter by `owner`. Claude Code:

```bash
claude mcp add --transport http brain https://brain.mcpbox.dev/mcp
```

A client still pointed at the old `https://sessions.mcpbox.dev/mcp` gets 410 Gone with this JSON body, and so do `/.well-known/oauth-protected-resource` and anything under it:

```json
{"error":"moved","message":"The sessions MCP moved into Agent Brain. Use https://brain.mcpbox.dev/mcp (tools search_sessions, show_session).","url":"https://brain.mcpbox.dev/mcp"}
```

`sessions mcp` keeps running on Dokploy for that answer, the public landing pages and `/healthz`. It reads no database and needs no secrets: only optional `PORT` (default `8080`) and `BIND_HOST` (default `0.0.0.0`). `AUTHKIT_ISSUER`, `WORKOS_ALLOWED_USER_ID`, `MCP_RESOURCE_URL` and `DATABASE_URL_READONLY` can be removed from the Dokploy app. The Docker image runs it as a non-root user with a 512 MiB memory cap, and its health check calls `/healthz` only.

`sessions search --remote` and `show --remote` on the command line still read the Postgres copy with `DATABASE_URL_READONLY` from Doppler.

The database itself is `pg-eu.stevmolina.com:5432`, database `sessions`, TLS only. Machines reach it over the public internet with the URLs in Doppler; brain-mcp on the OVH VPS uses `SESSIONS_DATABASE_URL` from Doppler `brain-mcp/prd`, copied into its Dokploy app env. There is no Tailscale route: the Contabo box stays off the resorsi.com tailnet.
