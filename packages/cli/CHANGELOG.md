# Changelog

All notable changes to `relayfile` (CLI) are documented here.
Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased - Patch]

### Added

- Hidden `relayfile __command-spec --json` subcommand, which emits relayfile's command tree as JSON. It is how `@relayfile/sdk/relay-cli` — the surface the `agent-relay` CLI mounts as `agent-relay file` — knows relayfile's commands without the binary being present. `relayfile writeback retry` also accepts `--op-id` as a kebab-case alias for `--opId`, which stays supported.

### Changed

- The `relayfile` bin shim no longer carries its own copies of binary resolution or the Cloud sign-in preflight; both moved into `@relayfile/sdk/relay-cli` (a new dependency of this package) so the `relayfile` command and `agent-relay file` share one implementation and cannot diverge. `relayfile --version` still answers without any binary lookup, and every command keeps its existing behavior, stdio, and exit codes.

### Security

- `relayfile listen --run` no longer splices event values into the shell command. `{{path}}`, `{{event}}` and the other placeholders now expand to quoted `RELAYFILE_EVENT_*` variables, so text in a remote event cannot run as a command. Existing templates keep working inside single, double or no quotes and in here-documents, except one with a quoted delimiter (`<<'EOF'`), where the shell expands nothing. A template that hands a value to a second shell (`sh -c '… {{path}}'`), to `eval` or to shell arithmetic (`$(( ))`) is still unsafe; read the event from stdin there.
- Integration connect links open only when they are `http(s)` URLs.
- CLI config, the private mount state file, the listen log and the installed service definition are now readable by their owner only. The mount directory and its `.relay/` contents keep their documented modes.
- Files under a mount's `.relay/` directory and digests are no longer read through symlinks that point outside the mount.

### Fixed

- `relayfile-mount --once` now treats a per-cycle deadline during an incomplete bootstrap as resumable: it reports `mount bootstrapping: bootstrap incomplete (in progress)` and exits 0 so a later bounded run can resume. A root-context deadline remains a nonzero failure.
- `RELAYFILE_MOUNT_CORRELATION_ID` now pins one validated, log-safe request correlation across every bulk read, point fallback, export, and retry made by a mount process, enabling exact per-mount request attribution without exposing the raw identifier in logs.
- `relayfile-mount --version` now reports the exact packaged release without requiring credentials or a running service, and release builds inject the same version symbol exercised by qualification.
- Fresh-user setup now creates and resolves the prompted Cloud workspace before minting delegated credentials, so Cloud app UUIDs are never sent to Relayfile-only routes. Hosted setup never reuses a shared catalog row by display name alone: it verifies exact stored Cloud IDs against the current session, creates when no current binding exists, and preserves colliding self-hosted or stale rows unchanged. Workspace create/list/current resolve the canonical hosted session before the self-hosted API-key file while preserving that file unchanged, and `relayfile logout` now revokes and clears the hosted session created by login instead of claiming the user was already logged out.
- Mount bootstrap stalls now terminate the CLI daemon after the persisted retry limit, survive supervisor restarts without rereading already committed files, and surface as `mount: stalled` with the blocked path. Bootstrap progress uses the tree API's authoritative file total when safe, suppresses totals that include pruned runtime subtrees, and never renders a synthetic `/0` denominator.
- Cloud session auth no longer shells out to `agent-relay cloud session`. The CLI reads the canonical credential file shared with the Agent Relay Cloud SDK (`~/.agentworkforce/relay/cloud-auth.json`), or the `CLOUD_API_*` environment, and refreshes preemptively — an access token within five minutes of expiry, or a refresh token within 24 hours of its own expiry — through Cloud's `/api/v1/auth/token/refresh` endpoint, writing the rotated pair back under the same lock Agent Relay uses. This restores auto-recovery from a routine token expiry. A session supplied through `CLOUD_API_*` is refreshed in memory only and never written to disk; an access token supplied with no refresh token is used as-is and never refreshed.
- Relayfile no longer reads `AGENT_RELAY_BIN` to locate the `agent-relay` CLI. Agent Relay uses that variable for the *broker* binary, so every relay-spawned agent pointed Relayfile at `agent-relay-broker` — which has no `cloud` or `workspace` subcommand — and a routine expiry surfaced as `agent-relay CLI >= 8.7.0 required`. Use `RELAYFILE_AGENT_RELAY_BIN` to override the CLI path; otherwise `agent-relay` is resolved from `PATH`.
- The `agent-relay` CLI compatibility probe now names the exact argv it ran, the binary it ran it with, and how that binary was resolved. It no longer probes `cloud session`, since Relayfile does not use it.
- Delegated-credential recovery errors no longer blame a healthy Agent Relay cloud session or direct users to log in again. They report that automatic Cloud re-mint failed and preserve the underlying re-mint error; regression coverage now exercises both the re-mint and ordinary refresh arms while `AGENT_RELAY_BIN` points at a broker with no `cloud` subcommand.
- The read-only degraded mount now reports the cause that produced it instead of one fixed sentence, and explicitly classifies recovery as retryable or requiring human action. A transient re-mint failure names the underlying error and states that Relayfile will retry; a missing or fully expired Cloud session, or scopes Cloud refuses to mint, are reported as needing a new sign-in or corrected scopes, because no amount of retrying restores those. The recorded cause is also updated while the mount stays degraded, so a stall that begins transient and later becomes unrecoverable stops advertising a retry that can no longer succeed, while changing request IDs within the same class no longer defeat the degraded-notice throttle.

### Changed

- Bare `npx relayfile@latest` is now a hosted GitHub quickstart using the current directory name and `./relayfile-mount` defaults. Its npm entrypoint uses a small bundled slice of the Agent Relay Cloud SDK for browser/device login and session refresh, so setup does not invoke or require the `agent-relay` CLI.

- The minimum `agent-relay` CLI version now gates workspace resolution only. A CLI without a `cloud` subcommand no longer blocks Relayfile's cloud session.

- `relayfile integration list` and the local integration control plane now honor `RELAYFILE_CLOUD_TOKEN` and bound optional runtime-status enrichment, avoiding provider-status timeouts when explicit Cloud credentials are available or the runtime data plane is slow.
- `relayfile status` now distinguishes queue lag from provider-event silence, warns when a feed has been idle for 24 hours by default (configurable via `RELAYFILE_EVENT_SILENCE_THRESHOLD`), and exposes `eventStatus` and `eventIdleSeconds` in JSON output.

## [0.10.39] - 2026-07-31

_No user-visible changes in this release._

## [0.10.38] - 2026-07-30

_No user-visible changes in this release._

## [0.10.37] - 2026-07-26

_No user-visible changes in this release._

## [0.10.36] - 2026-07-22

_No user-visible changes in this release._

## [0.10.35] - 2026-07-21

_No user-visible changes in this release._

## [0.10.34] - 2026-07-21

_No user-visible changes in this release._

## [0.10.33] - 2026-07-21

_No user-visible changes in this release._

## [0.10.32] - 2026-07-20

_No user-visible changes in this release._

## [0.10.31] - 2026-07-19

_No user-visible changes in this release._

## [0.10.30] - 2026-07-18

_No user-visible changes in this release._

## [0.10.29] - 2026-07-18

_No user-visible changes in this release._

## [0.10.28] - 2026-07-17

_No user-visible changes in this release._

## [0.10.27] - 2026-07-17

_No user-visible changes in this release._

## [0.10.26] - 2026-07-15

_No user-visible changes in this release._

## [0.10.25] - 2026-07-14

_No user-visible changes in this release._

## [0.10.24] - 2026-07-13

_No user-visible changes in this release._

## [0.10.23] - 2026-07-13

_No user-visible changes in this release._

## [0.10.22] - 2026-07-11

_No user-visible changes in this release._

## [0.10.21] - 2026-07-11

_No user-visible changes in this release._

## [0.10.20] - 2026-07-08

_No user-visible changes in this release._

## [0.10.19] - 2026-06-29

### Fixed

- Hardened the local control-plane daemon with serialized binding updates, socket permission guarding, explicit HTTP timeouts, and an OpenAPI-documented API-version header on `/v1/hello`.

## [0.10.16] - 2026-06-29

### Fixed

- `relayfile integration bind` now accepts provider-native resources for Slack channels, GitHub repositories, Linear teams, and Telegram chats, resolving them to matching VFS path globs while preserving explicit `/`-prefixed globs.

## [0.10.15] - 2026-06-28

_No user-visible changes in this release._

## [0.10.13] - 2026-06-27

_No user-visible changes in this release._

## [0.10.12] - 2026-06-24

_No user-visible changes in this release._

## [0.10.11] - 2026-06-24

_No user-visible changes in this release._

## [0.10.10] - 2026-06-23

_No user-visible changes in this release._

## [0.10.9] - 2026-06-20

_No user-visible changes in this release._

## [0.10.8] - 2026-06-19

_No user-visible changes in this release._

## [0.10.7] - 2026-06-19

_No user-visible changes in this release._

## [0.10.6] - 2026-06-19

_No user-visible changes in this release._

## [0.10.5] - 2026-06-18

_No user-visible changes in this release._

## [0.10.1] - 2026-06-18

_No user-visible changes in this release._

## [0.10.0] - 2026-06-18

_No user-visible changes in this release._

## [0.9.6] - 2026-06-17

_No user-visible changes in this release._

## [0.9.5] - 2026-06-17

_No user-visible changes in this release._

## [0.9.4] - 2026-06-17

_No user-visible changes in this release._

## [0.9.3] - 2026-06-17

_No user-visible changes in this release._

## [0.9.2] - 2026-06-17

_No user-visible changes in this release._

## [0.9.1] - 2026-06-17

_No user-visible changes in this release._

## [0.9.0] - 2026-06-16

_No user-visible changes in this release._

## [0.8.30] - 2026-06-15

_No user-visible changes in this release._

## [0.8.29] - 2026-06-15

_No user-visible changes in this release._

## [0.8.28] - 2026-06-15

_No user-visible changes in this release._

## [0.8.27] - 2026-06-15

_No user-visible changes in this release._

## [0.8.26] - 2026-06-14

_No user-visible changes in this release._

## [0.8.25] - 2026-06-14

_No user-visible changes in this release._

## [0.8.24] - 2026-06-14

_No user-visible changes in this release._

## [0.8.23] - 2026-06-11

_No user-visible changes in this release._

## [0.8.22] - 2026-06-10

_No user-visible changes in this release._

## [0.8.21] - 2026-06-09

_No user-visible changes in this release._

## [0.8.19] - 2026-06-08

_No user-visible changes in this release._

## [0.8.18] - 2026-06-08

_No user-visible changes in this release._

## [0.8.17] - 2026-06-07

_No user-visible changes in this release._

## [0.8.16] - 2026-06-07

_No user-visible changes in this release._

## [0.8.15] - 2026-06-06

_No user-visible changes in this release._

## [0.8.14] - 2026-06-06

_No user-visible changes in this release._

## [0.8.13] - 2026-06-06

_No user-visible changes in this release._

## [0.8.12] - 2026-06-06

_No user-visible changes in this release._

## [0.8.11] - 2026-06-06

_No user-visible changes in this release._

## [0.8.10] - 2026-06-05

_No user-visible changes in this release._

## [0.8.9] - 2026-06-02

_No user-visible changes in this release._

## [0.8.8] - 2026-06-01

_No user-visible changes in this release._

## [0.8.7] - 2026-05-31

_No user-visible changes in this release._

## [0.8.6] - 2026-05-31

_No user-visible changes in this release._

## [0.8.5] - 2026-05-30

_No user-visible changes in this release._

## [0.8.4] - 2026-05-28

_No user-visible changes in this release._

## [0.8.3] - 2026-05-27

_No user-visible changes in this release._

## [0.8.2] - 2026-05-27

_No user-visible changes in this release._

## [0.8.1] - 2026-05-27

_No user-visible changes in this release._

## [0.8.0] - 2026-05-26

_No user-visible changes in this release._

## [0.7.40] - 2026-05-25

_No user-visible changes in this release._

## [0.7.39] - 2026-05-23

_No user-visible changes in this release._

## [0.7.38] - 2026-05-22

_No user-visible changes in this release._

## [0.7.37] - 2026-05-22

_No user-visible changes in this release._

## [0.7.36] - 2026-05-22

_No user-visible changes in this release._

## [0.7.35] - 2026-05-22

_No user-visible changes in this release._

## [0.7.34] - 2026-05-22

_No user-visible changes in this release._

## [0.7.33] - 2026-05-21

_No user-visible changes in this release._

## [0.7.32] - 2026-05-21

_No user-visible changes in this release._

## [0.7.31] - 2026-05-21

_No user-visible changes in this release._

## [0.7.30] - 2026-05-21

_No user-visible changes in this release._

## [0.7.29] - 2026-05-21

_No user-visible changes in this release._

## [0.7.28] - 2026-05-21

_No user-visible changes in this release._

## [0.7.27] - 2026-05-21

_No user-visible changes in this release._

## [0.7.26] - 2026-05-21

_No user-visible changes in this release._

## [0.7.25] - 2026-05-21

_No user-visible changes in this release._

## [0.7.24] - 2026-05-20

_No user-visible changes in this release._

## [0.7.23] - 2026-05-19

_No user-visible changes in this release._

## [0.7.22] - 2026-05-18

_No user-visible changes in this release._

## [0.7.21] - 2026-05-15

_No user-visible changes in this release._

## [0.7.20] - 2026-05-14

_No user-visible changes in this release._

## [0.7.19] - 2026-05-14

_No user-visible changes in this release._

## [0.7.18] - 2026-05-14

_No user-visible changes in this release._

## [0.7.17] - 2026-05-14

_No user-visible changes in this release._

## [0.7.16] - 2026-05-14

_No user-visible changes in this release._

## [0.7.15] - 2026-05-14

_No user-visible changes in this release._

## [0.7.14] - 2026-05-14

_No user-visible changes in this release._

## [0.7.13] - 2026-05-13

_No user-visible changes in this release._

## [0.7.12] - 2026-05-13

_No user-visible changes in this release._

## [0.7.11] - 2026-05-12

_No user-visible changes in this release._

## [0.7.10] - 2026-05-12

_No user-visible changes in this release._

## [0.7.9] - 2026-05-12

_No user-visible changes in this release._

## [0.7.8] - 2026-05-11

_No user-visible changes in this release._

## [0.7.7] - 2026-05-11

_No user-visible changes in this release._

## [0.7.6] - 2026-05-11

_No user-visible changes in this release._

## [0.7.5] - 2026-05-11

_No user-visible changes in this release._

## [0.7.4] - 2026-05-09

_No user-visible changes in this release._

## [0.7.3] - 2026-05-09

_No user-visible changes in this release._

## [0.7.2] - 2026-05-09

_No user-visible changes in this release._

## [0.7.1] - 2026-05-09

_No user-visible changes in this release._

## [0.7.0] - 2026-05-08

_No user-visible changes in this release._

## [0.6.15] - 2026-05-08

_No user-visible changes in this release._

## [0.6.14] - 2026-05-08

_No user-visible changes in this release._

## [0.6.13] - 2026-05-08

_No user-visible changes in this release._

## [0.6.11] - 2026-05-07

_No user-visible changes in this release._

## [0.6.10] - 2026-05-07

_No user-visible changes in this release._

## [0.6.9] - 2026-05-06

_No user-visible changes in this release._

## [0.6.8] - 2026-05-06

_No user-visible changes in this release._

## [0.6.7] - 2026-05-06

_No user-visible changes in this release._

## [0.6.6] - 2026-05-06

_No user-visible changes in this release._

## [0.6.5] - 2026-05-06

_No user-visible changes in this release._

## [0.6.4] - 2026-05-06

_No user-visible changes in this release._

## [0.6.3] - 2026-05-05

_No user-visible changes in this release._

## [0.6.2] - 2026-05-05

_No user-visible changes in this release._

## [0.6.1] - 2026-05-01

_No user-visible changes in this release._

## [0.6.0] - 2026-04-30

_No user-visible changes in this release._

## [0.5.3] - 2026-04-24

_No user-visible changes in this release._

## [0.5.2] - 2026-04-24

_No user-visible changes in this release._

## [0.5.1] - 2026-04-23

_No user-visible changes in this release._

## [0.5.0] - 2026-04-21

_No user-visible changes in this release._

## [0.4.0] - 2026-04-21

_No user-visible changes in this release._

## [0.2.2] - 2026-04-20

### Fixed
- Publish workflow now attaches `relayfile-mount` binaries to GitHub releases alongside `relayfile`. ([#51])

## [0.2.0] - 2026-04-19

### Added
- Ship the `@relayfile/local-mount` package via the monorepo publish workflow. ([#47])

## [0.1.13] - 2026-04-17

### Added
- `relayfile observer` — launch the file-observer dashboard from the CLI. ([#46])

### Fixed
- Default the observer to the live router path.
- Reduce WebSocket polling overhead in mount mode. ([#45])

## [0.1.12] - 2026-04-17

### Fixed
- Default to the hosted relayfile API so first-run no longer requires `--host`. ([#44])
- Speed up mount bootstrap by seeding from an export snapshot. ([#44])

## [0.1.11] - 2026-04-17

### Added
- Support a default workspace selection so repeat invocations skip the picker. ([#43])

## [0.1.10] - 2026-04-17

### Fixed
- Package native Go binaries into the npm distribution. ([#42])

## [0.1.7] - 2026-04-11

### Fixed
- Upload raw binaries to GitHub releases. ([#34])

[Unreleased]: https://github.com/AgentWorkforce/relayfile/compare/v0.10.39...HEAD
[0.10.39]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.39
[0.10.38]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.38
[0.10.37]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.37
[0.10.36]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.36
[0.10.35]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.35
[0.10.34]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.34
[0.10.33]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.33
[0.10.32]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.32
[0.10.31]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.31
[0.10.30]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.30
[0.10.29]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.29
[0.10.28]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.28
[0.10.27]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.27
[0.10.26]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.26
[0.10.25]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.25
[0.10.24]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.24
[0.10.23]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.23
[0.10.22]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.22
[0.10.21]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.21
[0.10.20]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.20
[0.10.19]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.19
[0.10.16]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.16
[0.10.15]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.15
[0.10.13]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.13
[0.10.12]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.12
[0.10.11]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.11
[0.10.10]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.10
[0.10.9]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.9
[0.10.8]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.8
[0.10.7]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.7
[0.10.6]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.6
[0.10.5]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.5
[0.10.1]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.1
[0.10.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.10.0
[0.9.6]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.6
[0.9.5]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.5
[0.9.4]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.4
[0.9.3]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.3
[0.9.2]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.2
[0.9.1]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.1
[0.9.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.9.0
[0.8.30]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.30
[0.8.29]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.29
[0.8.28]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.28
[0.8.27]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.27
[0.8.26]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.26
[0.8.25]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.25
[0.8.24]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.24
[0.8.23]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.23
[0.8.22]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.22
[0.8.21]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.21
[0.8.19]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.19
[0.8.18]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.18
[0.8.17]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.17
[0.8.16]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.16
[0.8.15]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.15
[0.8.14]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.14
[0.8.13]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.13
[0.8.12]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.12
[0.8.11]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.11
[0.8.10]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.10
[0.8.9]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.9
[0.8.8]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.8
[0.8.7]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.7
[0.8.6]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.6
[0.8.5]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.5
[0.8.4]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.4
[0.8.3]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.3
[0.8.2]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.2
[0.8.1]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.1
[0.8.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.8.0
[0.7.40]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.40
[0.7.39]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.39
[0.7.38]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.38
[0.7.37]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.37
[0.7.36]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.36
[0.7.35]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.35
[0.7.34]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.34
[0.7.33]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.33
[0.7.32]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.32
[0.7.31]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.31
[0.7.30]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.30
[0.7.29]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.29
[0.7.28]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.28
[0.7.27]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.27
[0.7.26]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.26
[0.7.25]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.25
[0.7.24]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.24
[0.7.23]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.23
[0.7.22]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.22
[0.7.21]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.21
[0.7.20]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.20
[0.7.19]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.19
[0.7.18]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.18
[0.7.17]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.17
[0.7.16]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.16
[0.7.15]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.15
[0.7.14]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.14
[0.7.13]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.13
[0.7.12]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.12
[0.7.11]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.11
[0.7.10]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.10
[0.7.9]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.9
[0.7.8]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.8
[0.7.7]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.7
[0.7.6]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.6
[0.7.5]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.5
[0.7.4]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.4
[0.7.3]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.3
[0.7.2]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.2
[0.7.1]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.1
[0.7.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.7.0
[0.6.15]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.15
[0.6.14]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.14
[0.6.13]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.13
[0.6.11]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.11
[0.6.10]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.10
[0.6.9]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.9
[0.6.8]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.8
[0.6.7]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.7
[0.6.6]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.6
[0.6.5]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.5
[0.6.4]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.4
[0.6.3]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.3
[0.6.2]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.2
[0.6.1]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.1
[0.6.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.6.0
[0.5.3]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.5.3
[0.5.2]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.5.2
[0.5.1]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.5.1
[0.5.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.5.0
[0.4.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.4.0
[0.2.2]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.2.2
[0.2.0]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.2.0
[0.1.13]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.1.13
[0.1.12]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.1.12
[0.1.11]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.1.11
[0.1.10]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.1.10
[0.1.7]: https://github.com/AgentWorkforce/relayfile/releases/tag/v0.1.7
[#34]: https://github.com/AgentWorkforce/relayfile/pull/34
[#42]: https://github.com/AgentWorkforce/relayfile/pull/42
[#43]: https://github.com/AgentWorkforce/relayfile/pull/43
[#44]: https://github.com/AgentWorkforce/relayfile/pull/44
[#45]: https://github.com/AgentWorkforce/relayfile/pull/45
[#46]: https://github.com/AgentWorkforce/relayfile/pull/46
[#47]: https://github.com/AgentWorkforce/relayfile/pull/47
[#51]: https://github.com/AgentWorkforce/relayfile/pull/51
