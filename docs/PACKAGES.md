# Package Notes

How each `internal/` package works: its files, rules, versions and limits. Read
a package's entry before changing it, and update the entry in the same PR.

[`docs/CONTRACT.md`](CONTRACT.md) is authoritative; "CONTRACT §x" refers to its
sections. For the overall data flow see
[Architecture Overview](ARCHITECTURE_OVERVIEW.md). The one-line map of every
package, including the small ones with no entry here, is in
[`AGENTS.md`](../AGENTS.md#key-packages).

## `internal/db`

pgxpool-based DB handle; schema migrations (goose, `migrations/`); job queue; search;
chunks.

## `internal/worker`

Polls completed transcripts, chunks via segments, embeds, stores.

## `internal/monitor`

Walks BOOKS_DIR, inserts pending jobs (dedup by SHA-256).

## `internal/mcp`

MCP server (10 tools: 8 read-only, 2 correction-review writes), MCP Apps pages
(`internal/mcp/views`, built from [`views/`](../views/README.md)), status dashboard, control
API, `/servers` Models page (role board). See
[`internal/mcp/README.md`](../internal/mcp/README.md) and
[`docs/API_REFERENCE.md`](API_REFERENCE.md) for full details.

## `internal/runnerfollow`

`RUNNER_FOLLOW_SERVER_VERSION` (CONTRACT §1.4 "Following the server version"): the mcp
server's startup + 60 s tick that writes its release tag (`vX.Y.Z`; dev builds never)
into `runner_control.desired_runner_version` with source `follow`.

Pure `Decide` (empty request → follow; operator/NULL source wins; own target replaced
only by a strictly newer release; ticks never re-request it after `failed` — an
operator's clear re-arms following and is the retry; nothing written while the runner
reports a fresh `updating`, bound `db.RunnerUpdateInFlightBound` 15 min) + a
compare-and-set write (`db.FollowRunnerVersion`), so replicas, concurrent operator
writes and an attempt starting mid-tick are safe.

The runner's update-state stamps are target-scoped (`version`).

Enable only after every mcp replica runs a release that has it (staged rollout).

## `internal/chunker`

Text splitter by token, word or character; the worker splits by token.

## `internal/openai`

OpenAI-compatible embeddings client; resolves its endpoint through the AI registry's
`embeddings` role (CONTRACT §2.14).

## `internal/asr`

ASR backend capability vocabulary (CONTRACT §2.13): closed capability enum +
`ParseCapabilities` (drops unknown keys), recommended `family`/`runtime` ids +
`KnownFamily`/`KnownRuntime` label helpers. Pure leaf package (no DB/HTTP deps).

## `internal/eval`

Read-only LLM-as-judge (CONTRACT §2.15, `earmark eval`): READS transcript chunks,
INSERTs `transcript_findings` as **proposed patches**. NEVER edits transcripts —
applying is `internal/patch`'s job.

Replies are pinned to a JSON schema via `response_format` (verified supported by
Ollama's OpenAI-compatible endpoint).

System prompt `judge@v2` by default (propose `step_version` 2; `judge@v3`, which adds
the book record, is opt-in through `earmark eval --judge-prompt v3` or the propose pin
param `judge_prompt`): sound-alike mishearings only, ≤520 cl100k tokens
(`TestSystemPromptTokenBudget`).

**Pre-filters** (`prefilter.go`) drop findings decide's rung 0 would reject on shape
alone — `unsupported_issue_type`, `anchor_missing`, `not_word_bounded`,
`not_substitution`, `window_too_long`, `bad_insertion`, `not_a_removal`; substitutions
are measured per changed hunk with a copy of rung0@v2's tokenizer and word alignment,
and the parse-time `cosmetic_only` is a copy of rung 0's own test, so no filter is
stricter than rung 0 (`TestPrefilterNeverStricter`) — after the parse-time
`empty_span`/`empty_correction`/`cosmetic_only` and before the confidence floor and cap;
every drop is reported per reason (`RunStats.Dropped`, `--dump`,
`earmark_judge_dropped_findings_total{reason}`).

Self-contained on purpose: it never imports `internal/decide` (it does use
`internal/phonetic` and `internal/patch`).

Unusable replies **fail closed** — `ErrThinkingOnlyResponse`, `ErrEmptyResponse`,
`ErrTruncatedResponse` (`finish_reason` `length`), `ErrRefusalResponse`
(`content_filter`), and `ErrInvalidReply` (content that is not findings JSON,
`invalid_reply`) — so the chunk is skipped and the transcript is never latched as judged
with zero findings.

**Judge calls** (`calls.go`, CONTRACT §2.15 "Judge calls"): a per-call deadline
(`CallPolicy`, default 180s), retries of 429/5xx (Retry-After)/timeouts/transient
transport errors with jittered backoff (never a reply-level failure; `earmark eval
--retries` defaults to 4, the worker's judge does not retry), and with `SetCallLog`
every attempt logged in `fn_calls` as fn `judge_chunk` (written via `db.InsertFnCall`
directly, not `internal/fn`) and an answered chunk served from there.

**Judge passes** (`pass.go`): `OpenPass` / `PassClose` + `db.CommitJudgePass` record one
`judge_passes` row per transcript judged by `--rejudge`, `--backfill-*` and the worker;
`JudgeChunks` judges concurrently under a shared `Limiter`.

`AI_ENDPOINTS` options (`temperature`, `max_tokens` default 8192, `top_p`, unknown keys)
are sent; temperature is omitted on hosted routes (`anthropic/`, `openrouter/`,
`openai/`) unless configured (CONTRACT §2.15 "Request parameters").

Thinking knobs (`thinking.go`, CONTRACT §2.15 "Thinking controls"): per field, the
propose model setting's `reasoning_effort` / `chat_template_kwargs` params > `EVAL_*`
env > route default (local: suppress thinking; hosted: send neither); recipe params only
where they differ from the route default. A propose `temperature` param outranks the
endpoint option and the route default.

Chat endpoint resolved via `AI_ROLES["eval"]` (registry, CONTRACT §2.14) falling back to
`EVAL_CHAT_*` env vars.

## `internal/patch`

Decision-gated **replayable correction overlay** for eval findings (CONTRACT §2.17): a
reviewer or a registered decide recipe decides, and every state change is logged in
`finding_events` (version history; `db.SetPatchStateBulk`, `db.FindingHistory`,
`db.TranscriptPatchSetAt`).

`transcript_chunks` is a disposable projection — the worker rebuilds it from the
immutable transcript source on every embed — so corrections are never written into chunk
text; they live in `transcript_findings` and are **replayed** onto the regenerated text:
`ApplyCorrections` (pure, strict) / `Replay` (lenient, quarantines unusable patches as
`stale` with a reason).

Resolves all spans against the pristine text and splices in **descending** offset order,
which is what makes a rebuild byte-identical.

The splice carries the span's capitalisation onto an all-lowercase correction (`Recase`,
CONTRACT §2.17 "Capitalisation"; title case for an added word only on a
`misheard_proper_noun`, via `Patch.IssueType`); `suggested_correction` is never
rewritten.

Also owns the `proposed→accepted→applied→reverted` state machine (plus `unanchorable`,
the non-terminal parking state `earmark reanchor` uses, `duplicate` — agrees with
`duplicate_of`, never replayed — and the terminal `superseded` archive, and
`patch.Reanchor`, the word-bounded span re-locator behind it), rune-indexed anchor
resolution (`Locate` refuses rather than guessing when a span is ambiguous), and
chunk-hash verification so a correction never edits a revision the judge did not review.

Separate from `internal/eval` **on purpose**: it is what keeps §2.15's read-only
guarantee mechanically true.

## `internal/decide`

The decide step (CONTRACT §2.19). **Rung 0** (`rung0.go`): pure deterministic checks run
before any model call — chunk hash + unique, word-bounded anchor
(`chunk_changed`/`anchor_missing`/`not_word_bounded`), cosmetic-only edits (incl.
same-reading re-spellings like `1937`), a per-hunk check for substitutions (`rung0@v2`:
token edit-distance hunks, each must sound alike; insert/delete-only hunks fail, letter
swaps fail `letter_swap`, a word that is exactly the other plus `s`/sibilant-`es`/`ed`
fails `inflection_only` unless `misheard_proper_noun`, capitalised or holding an
apostrophe, and >8 changed words in total fail `too_many_changes`, `number_artifact`
excepted), exact-repeat removal for `repeated_text`, 1–2-word insertion for
`dropped_word`, `unsupported_issue_type` for `other` — then the grouping of agreeing
findings (`group.go`: same span + stored `correction_key` → one representative decided,
the other proposed members recorded `duplicate` of it, never rejected; representative =
accepted/applied › existing representative › passes rung 0 › current propose recipe ›
newest) and per-chunk `Dedupe` (overlaps with any resolvable accepted/applied correction
are refused, even ones `patch.Replay` would quarantine for overlapping each other;
overlapping different fixes are only marked `Verdict.Conflicts` — every one is asked and
`RankConflicts` keeps the highest decide-model `p`; a member rejected on its own p is
not ranked; a loser is rejected `overlap_dup` only when the winner's accept is written
in the same transaction, else held `overlap_pending`; grouping keeps case and skips
cosmetic edits).

A pass only makes a finding eligible.

**`should_apply`** (`context.go`, `evidence.go`, `shouldapply.go`): `BuildContext`
(sentence = ASR segment, ±25 words, BEFORE/AFTER 20 words; ±25-word fallback when
segments don't reproduce the chunk), `RecordSentences`/`Relevant` over the ASIN
catalogue record (HTML stripped; ≤4 sentences/600 chars), `TextEvidence`
(`asin_verbatim`/`exact_repeat`/`none`), the `should_apply` call through `internal/fn`
(`jev-1.13.0` by default; the decide step's effective model — another pinned System One
model such as Clef via a runtime model setting is another recipe, CONTRACT §2.20)
(prompt `should_apply@v2`: question + state layout hashed together; bump the version on
any edit to either; the state deliberately never states the text evidence, keeping the
apply rule's two keys independent), and `Decide` (apply only at p ≥ apply_p with
evidence the policy allows; `dropped_word`/`number_artifact` capped at hold).

**Decide policy** (`policy.go`, CONTRACT §2.19 "Decide policy"): apply_p / reject_p /
apply_evidence / reject_requires_lowercase / reject_floor / lexicon_apply_p, per decide
model — `ResolvePolicy` layers per key: `--policy` > the decide step's pin params
(model_settings row = db, MODELS_FILE = env) > the built-in preset (`jev-*` = the
default, apply p ≥ 0.85 with either evidence; `clef*` = asin_verbatim, or book_lexicon
at lexicon_apply_p 0.20; rejects only lowercase replacements or p < 0.10) > the default;
validated merged (fail closed), and part of the recipe params (the fn_calls cache is not
keyed on params, so a policy change re-decides from cache).

`Evaluator.Evaluate` never errors — any outage, decode surprise or fallback model is a
retryable `hold`, never `apply`. Decides; persists nothing.

**Dry run** (`run.go`, `report.go`, `calibrate.go`; `earmark decide`, CONTRACT §2.19):
`DryRun` samples via `db.DecideSample`, loads chunks/segments/records in bounded
batches, runs rung 0 per chunk with the unsampled proposed findings as dedupe
competitors, evaluates through a bounded pool, and builds the `Report` (outcome × issue
× evidence, reasons, p histogram, latency, cost, backlog projection) and, with
`--calibrate`, agreement with `mcp:` human decisions plus an offline `phonetic_min_sim`
sweep. Writes only `recipes` + `fn_calls`.

**Concurrency and cold start** (`coldstart.go`, CONTRACT §2.19): `--concurrency`
defaults to 4 (a local model serves one call at a time; past 4 calls only queue);
`AskerFromConfig` wraps the System One client so every call made before the first one
returns gets `ColdStartTimeout` (2 min, a model load outlasts the 15 s default) — a
longer timeout only, never a warm-up call, so `fn_calls`, cache keys, recipe and
outcomes are untouched.

**Full run** (`apply.go`; `earmark decide --yes`): `Apply` pages `db.DecideWork`
(proposed + accepts by a non-equivalent recipe to re-check; skips the final verdicts of
this recipe and any recipe equivalent to it (differing only in build, CONTRACT §1.9),
retries `jev_unavailable` holds; `--shard` by `hashtext(transcript_id)`), computes with
no lock held, then writes per `--batch` transcripts via `db.ApplyDecisions` /
`db.ApplyRecheckDecisions` (SKIP LOCKED, chunk-hash recheck, a whole batch transaction
is tried up to 3 times on deadlock/serialization failure); `--limit`, `--max-accepts`.

Undo is `db.RevertDecisions` (`earmark decide revert`: recipe/finding/since, idempotent,
revokes decisions, re-flags chunks; duplicates follow their representative: rejected
with it when it leaves the overlay, back to proposed when it returns there).
`CurrentRecipe` feeds `current_recipes`; `db.DecisionCounts` feeds `earmark_decisions`.

**One spelling per book** (`spelling.go`, CONTRACT §2.19 "One spelling per book"; added
at step_version 4, recipe params `spelling_rule` `one_spelling@v1` +
`spelling_min_pilot` 3): a pass after `evaluateAll` and before `resolveConflicts` in
DryRun and Apply, one book model per book dir per run (`db.SpellingFindings`,
`db.StreamPilotText`, `db.StreamProductionText`, all bounded, sub-directories excluded;
a book over a cap, `db.ErrSpellingCapExceeded`, is skipped, logged and counted in
`Report.SpellingSkippedBooks`; a store that is not a `SpellingStore` skips the pass);
the contradiction leaves out findings the run itself rejects; only applies and
`AudioApplyHoldReasons` holds are re-labelled — hold `spelling_off_established` (targets
a spelling other than the book's strong one: the applied findings' single target, else
the only spelling ≥2 pilot models each contain ≥3 times with no competitor in any
pilot), hold `spelling_conflict` (contradictory group, no strong), apply
`spelling_established` (a `no_evidence` hold whose exact pair, original core → strong
spelling, was applied — a shared Metaphone key is not enough; pilots never promote) —
keeping p, `prior_reason` and the group in `finding_events.detail` (rung `spelling`).
The spelling_* reasons are not audio-liftable, which is how the audio-vote rung (not
wired to the pass) skips them. `EstablishedSpellings` is provided for a future context
consumer, not fed to the model.

**Book lexicon evidence** (`lexicon.go`, CONTRACT §2.19 "Book lexicon evidence"; added
at step_version 5, the current one; recipe params `lexicon_rule` `lexicon_words@v2` +
`lexicon_apply_p`): a pass after the spelling pass and before `resolveConflicts` in
DryRun and Apply, only when `apply_evidence` includes the policy-only kind
`book_lexicon`; each book's current lexicon (`LexiconStore`, `db.CurrentBookLexicon`)
read once per run; a rung-0-pass mishearing
(`misheard_proper_noun`/`misheard_word`/`homophone`) held with a reason in
`LexiconLiftReasons` (uncertain, no_evidence, evidence_excluded,
capitalised_replacement, spelling_*) that `lexmatch` supports, at p ≥ `lexicon_apply_p`,
becomes apply `lexicon_supported` (evidence stays `none` — the column's CHECK; the match
in `finding_events.detail`, rung `lexicon`); rejects are only counted
(`Report.Lexicon`).

**Audio-vote rung** (`audiovote.go`, `audioreport.go`; `earmark decide --audio-vote`,
CONTRACT §2.19 "Audio-vote rung"): a second, separately registered decide recipe
(`asr-vote`, never `current_recipes.decide`) over HELD findings with a counted vote
(`db.AudioVoteWork`, `db.CurrentASRVotes`: configured rule + `(model_id, revision)` +
the finding's chunk hash, latest per model). Re-runs rung 0 via `prepareWith` (no
segments/records); `AudioVoteRung.Evaluate` (pure): rung-0 fail → reject; all
`heard_original` → reject `asr_heard_original`, unless original and replacement sound
alike (`SoundAlikeCore`: normalised, shared end words stripped, per-word Double
Metaphone keys of ≥ `SoundAlikeMinKey` consonant sounds, or the space-free cores; → hold
`asr_soundalike`) or the issue type is in `AudioRejectHeldIssueTypes`
(`misheard_proper_noun` → hold `asr_reject_type_held`); recipe `asr_vote_decide@v2` /
step_version 2; all `heard_replacement` → apply `asr_agree` only when not a capped type,
the hold carries a p with reason uncertain/no_evidence/evidence_excluded, and every
overlapping fix is held `overlap_pending` naming it (`db.LatestDecisions`); else hold
(`asr_split`, `asr_vote_missing`, `asr_no_agreement`, `asr_agree_vetoed`,
`asr_agree_conflict`, `issue_type_capped`, `asr_soundalike`, `asr_reject_type_held`).
Holds are never written; applies/rejects go through `writeItems` → `db.ApplyDecisions`
with the votes in `finding_events.detail` (migration 19). Dry run writes nothing.

## `internal/spelling`

Pure "one spelling per book" model for decide's spelling pass (CONTRACT §2.19 "One
spelling per book"): `Core` (a finding's 1–2-token differing words, possessive dropped,
sound-alike gated), `Counts.Add` (unigram/bigram counts of wanted spellings, text not
kept), `Build` (union-find over a `Keyer`'s keys — default `MetaphoneKeyer`, unbounded
Double Metaphone primary of the letters — into groups with spellings, targets,
contradiction flag, per-spelling applied/pilot/production counts and the strong
spelling: `applied` single target, else `pilots`), `Book.Lookup`,
`Book.EstablishedSpellings`. No name list, no DB.

## `internal/lexmatch`

Pure rule behind decide's book-lexicon evidence (CONTRACT §2.19 "Book lexicon evidence",
`lexicon_words@v2`): `DecodeEntries` (reads only `term`/`aliases` of stored
`book_lexicons.terms` — `internal/lexicon` imports `internal/decide`, so decide cannot
import it), `NewVocab` (words ≥ 3 runes, function words dropped), `Vocab.Check` →
`Result` (verdicts `supported`, `no_hunk` — differing words not 1–2 each side —,
`added_not_lexicon`, `removed_lexicon`, `removed_function_word`, `removed_derived` — a
removed word is an added one plus a derivational suffix —, `added_common_only`,
`kept_unknown_word` — a kept replacement word is neither lexicon nor English, accents
folded by `Fold`).

Two embedded SCOWL 2020.12.07 lists (notice in `NOTICE` + `SCOWL-Copyright.txt`):
`commonwords.txt` (`IsCommon`, 11,112 words, sizes 10+20) and `englishwords.txt`
(`IsEnglish`, 68,783 more, sizes 35–60 + contractions, parsed on first use); changing
either, the suffixes, the function words or the tokens bumps `RuleID`. No DB.

## `internal/phonetic`

Pure phonetic matching for `internal/decide` (also used by `internal/eval`,
`internal/spelling` and `internal/asrpilot`): a Double Metaphone port of Apache Commons
Codec (Apache-2.0 — see `NOTICE`; tested against commons-codec's golden vectors) with
unbounded code length for phrases, `NumberReadings` (each numeral's spoken readings:
cardinal "two hundred forty", paired "two forty"/"nineteen eighty four", digit-by-digit;
decimals as "three point five"; at most `MaxReadings` = 27 per string, later numerals
pinned to cardinal; inputs over `MaxPhraseRunes` = 80 score 0), and `SoundAlike` (best
similarity over readings × primary/alternate codes, 1 − Levenshtein/max len;
`DefaultSoundAlikeThreshold` 0.67).

## `internal/labels`

Label-file parsing for `earmark labels import` (CONTRACT §2.15 "Labels and scorecards"):
the canonical JSONL schema (strict), the bake-off formats (`bakeoff`: `.json` dumps and
`verdict*.md` `` ```json `` appendices; `bakeoff-key`: `judge_items_key.json` +
`jlabels.py`). Reads files only — resolving items against chunks/findings and the
append-only insert are `db.ImportLabels`; the scorecard views (`finding_label_current`,
`recipe_scorecard`, `decide_scorecard`) are read by `db.RecipeScorecard` /
`db.DecideScorecard` with JIT off.

## `internal/batch`

`earmark batch` coordinator core (CONTRACT §1.4): drives `runner_control.phase` +
`run_limit` to run the pipeline in transcribe→analyze batches so the ASR model and eval
judge time-share one GPU.

Reads gpu-arbiter `/status` (read-only) to yield to games — either via a built-in HTTP
poll loop, or, when a gpu-arbiter binary resolves (PATH auto-detect or
`--arbiter-wait-cmd`/`ARBITER_WAIT_CMD`), delegated to the gpu-arbiter CLI's
`wait`/`status -q` subcommands (optional; never a hard dependency).

Dependency-injected (`PhaseStore`, `Arbiter`, optional `Waiter`, optional
`Locker`/`Lock` — `db.TryBatchLock`, a session `pg_try_advisory_lock` on a pinned pooled
connection; held → `ErrAlreadyRunning` before any `runner_control` access; a heartbeat
`Check`s ownership every poll interval and a loss cancels the run (`ErrLockLost`); the
exit restore is skipped only when `Successor` confirms another session holds the lock;
released after the restore; `--phase-timeout` bounds how long a Phase A may go without
progress → `ErrPhaseTimeout`) so phase transitions are unit-testable; always restores
idle on exit; DB-driven/resumable.

## `internal/asrpilot`

What decide's audio-vote rung still needs from the retired second-ASR pilot (CONTRACT
§1.11), pure: the vote vocabulary (`VoteRule` `asr_vote@v2`, `Vote*` =
`finding_asr_votes.vote`) and `Normalize`, the comparison form the votes were cast in
(lowercase, dashes split words, numerals spelt out, titles folded, punctuation dropped).
No DB. The vote procedure, the report and `cmd/asrpilot` were removed with migration 23.

## `internal/runs`

Step-run recorder (CONTRACT §1.10): `Start` → `Phase`/`Tick`/`Count`/`Progress` →
`Finish`, writing one `step_runs` row per `decide`/`decide revert`/`scan`/`eval` run.
Progress only touches memory; one writer goroutine writes at most every 2 s and at least
every 30 s (heartbeat), each write a short statement on the pool — never inside a decide
write transaction.

**Recording never fails the step**: errors are logged and swallowed, a failed insert is
retried, every method is a no-op on a nil `*Run`.

Stale (heartbeat > 2 min) is computed at read time by `db.StepRun.Stale`; nothing reaps
rows. `StartIfStore` lets a command's testable core record only when its store is the
real `*db.DB`.

## `internal/telemetry`

OpenTelemetry SDK wiring (CONTRACT §2.16): one MeterProvider read by the Prometheus
exporter (served on the existing `/metrics`) and, when `OTEL_EXPORTER_OTLP_ENDPOINT` is
set, an OTLP push; OTLP traces. Standard `OTEL_*` env only — no collector address in
code.

Owns `earmark_build_info`, `earmark_recipe_info`, `earmark_stale_items`,
`earmark_quality_index`, `earmark_decisions`, and the step-run series
`earmark_step_run_active{step,mode}`, `earmark_step_run_progress_ratio{step}`,
`earmark_step_run_items_total{step,outcome}` (read from `step_runs` by the ingest pod
every 15 s).

## `internal/fn`

Pure-function wrapper (CONTRACT §1.9 `fn_calls`): canonical-JSON input hash, cache
lookup/serve, recipe registration, one `fn_calls` row per call, a `systemone <model>`
gen_ai span with no content, and `earmark_model_calls_total` (incl. `outcome="cached"`).
Refuses unpinned models (`jev-latest`/`*-preview`). A reply from another model is stored
with `error_class='model_fallback'` and never served.

## `internal/systemone`

TypeSafe System One client (CONTRACT §2.14): `POST {base}/v1/systemone`, `GET
{base}/v1/models`; strict decode (`*DecodeError`), typed 422/429/5xx/timeout errors,
cost from `x-litellm-response-cost` else the input-token estimate.

Live smoke test `TestLiveSmoke` is skipped unless `EARMARK_SYSTEMONE_LIVE=1`.
`Client.With(opts…)` copies a client with its own options (shared transport). Never logs
bodies or the key.

## `internal/scan`

Chunk quality scan (CONTRACT §1.9 "Chunk scan", `earmark scan`): the `scan_chunk` pure
function (six System One questions per chunk, `scan_chunk@v1`), the state layout
(pristine text + neighbouring segments marked context-only), strict answer mapping (any
missing/mistyped answer → `invalid_reply`, never cached, no row), and the
`earmark_quality_index` arithmetic. Writes only `chunk_scan` (via `db.InsertChunkScan`)
and `fn_calls` (via `internal/fn`).

## `internal/lexicon`

Book lexicon (CONTRACT §2.21): the LiteLLM driver (`*LiteLLM`, `Generate(ctx, Request)
(Lexicon, error)`, called directly — no provider interface until a second driver
exists) — a strict-JSON-schema chat call through `AI_ROLES.lexicon` (runtime setting
step `lexicon`, CONTRACT §2.20) on the judge's chat client
(`eval.NewStructuredChatClient` with `OwnedOptions` web_search/web_search_context_size,
which only this client skips; bearer `eval.EndpointAPIKey` — apiKeyEnv else
options.apiKey; retries by `eval.CallPolicy.RetryDelay`; the judge's `EVAL_*` env knobs
are not read).

Prompt `lexicon@v1`, recipe step `lexicon` `step_version` 2. `Request`
(title/credits/series/catalogue description via `decide.StripHTML`/chapter titles minus
`GenericChapterTitle` ones/hints, normalised and capped), `DecodeTerms` (structure fails
closed — an off-schema reply, unknown kind/source, bad confidence or too many aliases is
`ErrInvalidReply`; text is sanitised per entry by `CleanEntry` — 1–48 runes of
letters/marks/digits/space/`'’-.`, ≥ 1 letter — a failing term is dropped with its
variants, a failing alias/sounds_like alone, counted in `Dropped`; nothing left is
`ErrEmptyLexicon`), `ASRTerms` (the runner-facing list: at most `MaxASRTerms` = 150
strings, terms and aliases counted alike — rank order, term then its aliases,
case-insensitive repeats skipped uncounted, stop at the first string past the cap; never
sounds_like; served as `asr_terms`, and on the ASR claim as `job.lexicon.asrTerms`),
`ErrorClass` + `FailureEvent` (a stored-mode failure → a `pipeline_events` stage
`lexicon` row, counted by `db.LexiconCoverage` with `transcripts.lexicon_id` — the
runner's complete `lexiconId`, kept when it is one of the book's lexicons (any
version) — and gated on `runner_reports.applies_lexicons`, migrations 26–28), web search
opt-in (`web_search_options`; run flag > setting param > endpoint option).

`GenerateForBook` loads the book through the `BookStore` seam (an ASIN via
`ResolveASIN`: ambiguous → `ErrAmbiguousASIN`) and stores via `db.InsertBookLexicon`
unless dry run, on a context detached from the caller's cancellation. No DB access of
its own.

## `internal/genai`

Telemetry helpers shared by the judge and `internal/fn`: the `earmark_model_calls`
counter, bounded error classes, endpoint description, `SameModel`.

## `internal/config`

Env-var configuration loader (incl. `ASR_SERVERS` registry + per-server backend
descriptor; and the `AI_ENDPOINTS`/`AI_ROLES` AI endpoint registry, CONTRACT §2.14, with
legacy `EMBEDDINGS_*` synthesis + role resolution).

Runtime step model settings (`stepsettings.go`, CONTRACT §2.20): `WithStepSettings`
(strict) / `WithValidStepSettings` (display) return a **clone** with each setting
applied — the role rebound to the named endpoint, or to a synthesized `<id>@<step>` copy
when it asks a shared endpoint for another model, and the step's `MODELS_FILE` pin
replaced wholesale when the model changes — so every consumer and recipe sees the
effective model unchanged; never mutates the base config. `StepSource`,
`OverrideSetting`, `DescribeStep`.

`MODELS_FILE` also carries the optional top-level `audio_vote` block (`AudioVoteConfig`:
rule + ≥2 `{model_id, revision}`, strict, validated; `ParseAudioModelFlag` for
`--audio-model`).
