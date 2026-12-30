# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.7.2] - 2026-12-30

### Removed
- Automatic routing no longer picks `claude-opus-5-6` by operator policy; `claude-opus-5-5` stays at the top tier (#60).

### Fixed
- Technical failover aliases move to the next model when a provider returns a refusal as an HTTP error (#55).
- Prose refusal detection switches when the model declines an offensive-security task, whatever its wording (#62).

## [0.7.1] - 2026-12-25

### Fixed
- Prose refusal detection catches refusals to execute, run or delegate a task, in English and Portuguese (#57).
- Portuguese refusals with an adverb after the negation, such as "Não posso, porém, orientar", reach Jev (#57).
- Prose refusal detection reads refusals the model writes into tool call arguments, not only its answer text (#57).

## [0.7.0] - 2026-12-22

### Added
- Opt-in `prose_refusal` on technical failover aliases moves to the next model on a Jev-confirmed refusal, streaming included (#50).
- Streamed `prose_refusal` answers hold at most 4 KiB of text before reaching the client (#50).
- The dashboard's Guarded section lists technical failover aliases and their refusal switches (#50).

### Changed
- Technical failover aliases move to the next model when an answer ends in a `content_filter` refusal (#50).

## [0.6.1] - 2026-12-22

### Fixed
- Technical failover stops when an error includes response output (#49).
- The performance alias now falls through models absent from a provider catalog (#48).
- Catalog failover needs a clean missing-model error: any conflicting code, raised flag, status, or output stops it (#48).
- The weekly updater unit template publishes the table to the current cliproxy LXC (`root@10.9.60.139`), not the retired host (#45).
- Production docs and Makefile now target the cliproxy LXC at `root@10.9.60.139` (#44).

## [0.6.0] - 2026-12-22

### Added
- Opt-in `route_policy` setting makes automatic routing prefer OpenAI and Anthropic subscriptions over every other route (#41).
- An open model served by the configured OrcaRouter provider replaces a subscription only with a lead of 15 points or more (#41).
- Automatic requests name the provider that serves the chosen route, so a shared paid route cannot answer for a subscription (#41).
- Failover moves to the next eligible model when the forced provider has no credential for the chosen one (#41).
- The weekly updater lists every chat model in the catalog and admits new ones without editing a file (#41).
- Each catalog model the updater does not admit is recorded in the table with its reason and first-seen date (#41).
- Models without a benchmark are admitted and serve only as a reserve when no scored model is usable (#41).
- `claude-opus-5-6` and `gpt-6.3-astra` are routed at the top tier (#41).

### Changed
- Models without scores no longer win extraction, ties or normal routing on price (#41).
- `table/tiers.yaml` lists excluded models in an `exclude` section, which also covers every `claude-fable-*` model (#41).

## [0.5.1] - 2026-12-14

### Fixed
- Technical failover retries the exact OpenAI retry notice with a request ID when CLIProxyAPI 8.0.79 loses the HTTP status, while generic `server_error` messages and conflicting codes still stop the chain.
- Reasoning prose in `choices` deltas and `response.reasoning_summary_text.delta` events no longer blocks a technical failover as if it were refusal metadata.

## [0.5.0] - 2026-12-13

### Added
- Plugin 0.5.0 supports `technical_failover` aliases that retry transient failures and empty answers without retrying refusals (#36).

### Fixed
- Technical failover now retries explicit gateway timeouts when CLIProxyAPI omits the HTTP 504 status.
- Technical failover stops on ambiguous request timeouts and permanent errors, even when the message suggests a retry (#38).
- Null refusal and safety metadata no longer prevent failover on empty answers or before stream output (#38).

## [0.4.1] - 2026-11-28

### Fixed
- Fallback calls to models with a provider prefix now appear in the dashboard's guarded chain counts.
- Daily dashboard files from 0.4.0 are migrated to the new chain keys when loaded.

## [0.4.0] - 2026-11-25

### Added
- "Auto Router" screen in the proxy management UI with router, guarded, cost, quality and error charts.
- Dashboard data covers 7, 30 or 90 days and survives restarts and plugin reloads.
- Optional `prices` config sets dashboard cost per model, including cache-read and subscription.
- Optional `stats_dir` config sets where the dashboard's daily files are stored.

## [0.3.0] - 2026-11-25

### Added
- Guarded alias `fallback` accepts an ordered list; refusals and fallback errors move down the list.
- Guarded aliases switch to the next model when an answer is empty.
- Guarded alias requests with three or more trailing tool failures run on the last fallback directly.
- Guarded alias switch logs name the model that failed in a `from` field.

## [0.2.4] - 2026-11-20

### Fixed
- Refusal-guarded aliases now switch to the fallback when the primary returns its safety refusal as an error.
- Streaming requests that fail to open now report the provider's error body.

## [0.2.3] - 2026-11-07

### Added
- Opt-in `prose_refusal` on guarded aliases switches on a Jev-confirmed plain-text refusal, for non-streaming requests (#27).
- Hermes provider plugin `cliproxy-guarded` sends guarded-alias requests without streaming (#29).

### Fixed
- Refusal-guarded aliases now detect refusals on real requests; the guard never matched the proxy's own format names (#27).

## [0.2.2] - 2026-11-05

### Changed
- Jev's math-data question now targets quantitative problems, not requests that merely cite IDs, SHAs, PR numbers or counts.

## [0.2.1] - 2026-11-05

### Changed
- `math-data` requests now rank models by Arena Math before GPQA Diamond; GPQA is multiple-choice science QA, and these requests are numeric data analysis.

## [0.2.0] - 2026-10-22

### Changed
- The plugin now builds against CLIProxyAPI v8, for v8 proxy hosts.
- `make install` now ships a version-named plugin file that the running proxy picks up without a restart.
- The router no longer picks `claude-fable-5` or `claude-fable-5-1`; they are now used only when requested by name.

### Fixed
- The production runbook no longer claims that overwriting the plugin file reloads it.

## [0.1.9] - 2026-10-15

### Added
- Opt-in `refusal_fallback` aliases re-run a safety-filtered answer on a configured fallback model.
- Streaming aliases hold back thinking until the first visible answer, so a refusal after thinking still switches.

## [0.1.8] - 2026-10-10

### Added
- Routed `gpt-6.1-sol` and `claude-sonnet-5-5` at the top tier, `claude-haiku-5-5` and `mimo-v2.6-pro` at mid, and `qwen-3.7-flash` at flash.

### Changed
- The weekly updater unit now publishes its table to production and hot-reloads it without a restart.
- The Go module path and plugin metadata now name `kamushadenes/cpa-plugin-auto-router` after the repository transfer.

### Fixed
- Retried a transient 404 from the terminal-bench and Scale leaderboard pages instead of dropping that week's benchmark update.
- Kept the other leaderboard pages' rows when one terminal-bench or Scale page fails, with that page's URL in the warning.
- Models measured only at a higher effort no longer vanish from benchmarks at lower thinking levels.

## [0.1.7] - 2026-10-01

### Added
- Added offline context-window filtering before model selection (#7).
- Documented the 1M auto-router context override for OMP clients (#7).
- Bounded Jev classification snippets to preserve input capacity (#7).
- Added an `X-Auto-Router-Tier` response header naming the routed tier (#9).
- Added a model-change notice to retry request bodies after a failover (#9).
- Raised difficulty one band after three explicitly failed tool calls in a row (#9).
- Raised state-changing requests (production, credentials, billing, shared infrastructure) to at least hard difficulty.
- Kept new sessions at routine or higher when the prompt tries to pick the model or tier.
- Logged the `sensitive`, `claim`, and `guard` values in each routing decision.
- Retried a firewall-blocked Jev call once with commands, paths and URLs removed.

### Changed
- Sessions now expire after 10 idle minutes instead of 1 hour, so trivial follow-ups can downgrade.
- Jev now sees the latest request (up to 4000 characters), two earlier turns, and session context.
- Secrets and harness wrappers are removed before text reaches Jev.
- Code blocks are replaced by a one-line description before text reaches Jev.
- Raised the `snippet_chars` default and cap from 1500 to 4000.
- Decision logs now report the effective difficulty, after guards and the tool-failure raise.
- A missing guard answer from Jev counts as zero instead of failing the classification.
- Moved production deployment to the dedicated cliproxy LXC (`root@10.23.23.12:/opt/cliproxy`); `make install` now copies there, and the production runbook documents the new host.

### Fixed
- Retry explicit request timeouts and stalled streams before any output is emitted (#9).
- Kept uncertain difficulty decisions within one band of the classifier without lowering existing sessions (#5).
- Corrected extreme difficulty confidence for requests classified directly by average effort (#5).
