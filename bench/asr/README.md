# ASR model bench

Scores candidate ASR models against **ground truth**: the four public-domain books in
the library (Frankenstein, Dracula, The Picture of Dorian Gray, The Worm Ouroboros),
read against their Project Gutenberg text. It reports WER/CER, proper-noun recall,
casing and punctuation F1, RTFx and peak VRAM, plus a side-by-side diff of every error
region across models.

It is a dev tool. It never writes to the database, and nothing here is deployed.
The retired second-ASR pilot (CONTRACT §1.11) was a different thing: it compared
models with production, not with the true text, and its votes still feed decide.

## Production baseline

`nvidia/parakeet-tdt-1.1b` as stored in `transcripts`, scored over all 111 tracks
(52.7 h) on 2026-12-01:

| book | WER | name recall | share of errors that are names |
|---|---|---|---|
| Frankenstein (PG 84) | 1.2% | 96.0% | 3% |
| Dracula (PG 345) | 2.3% | 92.5% | 6% |
| Dorian Gray (PG 174) | 2.1% | 92.8% | 8% |
| The Worm Ouroboros (PG 67090) | 5.6% | 37.6% | 46% |
| **all** | **3.2%** (CER 1.0%) | 62.6% | |

Ordinary prose is already near the floor. The fantasy book is where it fails: almost
half its errors are invented names (`juss → jus`, `corinius → corineus`,
`gro → grow`, `daha → dahar`). Casing and punctuation F1 are 0: production emits
neither.

The `core` set (2 whole chapters per book, 4.8 h) gives the same overall numbers
(3.2% WER, 62% names), so it is the default.

## Results with real name lists (core set, 2026-12-01)

The oracle rows (`--bias names`) live in jedwards1230/earmark#240's description. These
rows use **generated** lists instead: `earmark lexicon draft` (jedwards1230/earmark#247,
prompt `lexicon@v1`, `anthropic/claude-haiku-5-5` with web search, about $0.02 a book),
one list per book, kept in [`lexicons/haiku-web/`](lexicons/haiku-web/). They predate
the sanitiser and `--lexicon-aliases`: `run.py` sent the canonical terms only, top 60.

```bash
python bench/asr/run.py --manifest core/manifest.json --out core/results \
    --tag nemotron-3.5-transcribe+lex-haiku-web --backend nemotron --model <NVFP4.gguf> \
    --bias lexicon --lexicon-dir bench/asr/lexicons/haiku-web --batch 4
python bench/asr/score.py --manifest core/manifest.json --results core/results --out core/report  # writes core/report/report.md
```

Run on desktop-2 (8 core clips, 4.8 h) and scored on 2026-12-01; this table is
`report.md` from that run:

| model | WER | CER | names | casing F1 | sentence-end F1 | comma F1 | RTFx | peak VRAM |
|---|---|---|---|---|---|---|---|---|
| nemotron-3.5-transcribe + lex-haiku-web | **2.1%** | 0.7% | **88.3%** | 88.2% | 74.8% | 56.1% | 208.7 | 31.4 GB (whole card) |
| parakeet-tdt-0.6b-v2 | 3.0% | 1.0% | 65.4% | 88.4% | 86.4% | 78.6% | 482.2 | 17.4 GB |
| parakeet-tdt-0.6b-v2 + lexw-haiku-web (`--lexicon-words`) | 3.2% | 1.6% | 84.7% | 92.1% | 88.1% | 79.9% | 272.2 | 14.2 GB |
| production transcripts (stored) | 3.2% | 1.0% | 62.0% | 0 | 0 | 0 | — | — |
| parakeet-tdt-0.6b-v2 + lex-haiku-web | 5.8% | 3.7% | 77.3% | 91.3% | 86.2% | 77.9% | 271.3 | 14.2 GB |

Names are over the 1,169 reference proper-noun occurrences. Per book, WER / names:

| model | Frankenstein | Dracula | Dorian Gray | Worm Ouroboros |
|---|---|---|---|---|
| nemotron + lex-haiku-web | 0.9% / 90.0% | 1.5% / 98.3% | 1.7% / 98.0% | 3.2% / 81.0% |
| production | 1.5% / 90.0% | 1.8% / 90.2% | 2.3% / 96.0% | 5.5% / 36.5% |

Most of the name gain is The Worm Ouroboros. Parakeet's boosting tree needs single
name words (`--lexicon-words`); whole terms with titles and places raise its WER. The
lists are not deterministic: a second draw for the in-copyright Gate 0 books gave Harry
Potter 122 terms where the first gave 1.

## Gate 0: in-copyright books (`gate0.py`)

No reference text exists, so `gate0.py` scores against what earmark already knows: the
judge's applied corrections. Pass criteria and commands are in its docstring. Its name
lists:

- `lex/haiku-web*`: `earmark lexicon draft` output, sent with `--lexicon-aliases` so
  `run.py` sends exactly what production would. That means terms and aliases, cleaned,
  with `--bias-top` counting every string.
- `lex/judge-names`: free, from `gate0.py names`. These are the book's applied
  `misheard_proper_noun` fixes. Its P1 is an upper bound, because the strict sites are
  those same fixes.
- `lex/judge-names-heldout`: the same lists without the scored tracks. This is the
  honest estimate.

P3 counts every run of production words the candidate is missing, including words
before the first and after the last alignment anchor that the candidate does not match
word for word (an edge where under half match counts whole). That covers a transcript
that stops early or ends in invented text: `alien-clay-24` once came back with 1,155 invented
words in place of the audio's last 1,021, and its word ratio stayed inside 0.95–1.05.

An arm missing a result for any manifest clip fails (`INCOMPLETE`), and the missing
clips are listed in `gate0.json` and `gate0.md`. `fetch` exits with an error when two
tracks get the same clip id (per-disc track numbers) before it reads any cache, and
`fetch`/`names` warn when a query returns exactly its row cap.

## Drop guard (`guard.py`)

Nemotron 3.5 Transcribe sometimes skips a passage, loops, stops a window early,
writes its term list out as speech or invents a window, and replays of the same
request move the failures around. `guard.py` repairs a raw `run.py` result against
production's parakeet words for the same track (`gate0.py fetch` writes them to
`<work>/prod/`), which cannot fail that way:

1. **Detect.** It aligns the two on normalised words and flags runs of 5 or more
   production words missing, 40 or more with no exact match, 15 or more Nemotron
   words with no production counterpart, and windows that look bad: length outside
   0.97–1.03 of production's (in letters, so word splits do not count; skips flagged
   on their own are discounted), under half of production's words matched, an
   8-gram repeated 3 or more times beyond what production says, completion tokens
   per production word under 75% of the track's median, or a head made mostly of
   context terms that production does not say there.
2. **Retry.** Each flag is re-transcribed on silence-cut clips of at most 90 s with
   10 s of context, up to 3 tries (greedy, then temperature 0.2 with seeds 1 and 2),
   and the first try that aligns clean over the same span is spliced in.
3. **Fill.** A clip whose window failure survived every try is replaced by
   production's words for it; then every run of 8 or more production words still
   missing is inserted. Filled words are lowercase parakeet words marked `ref`.
   Shorter runs stay as Nemotron wrote them (`unresolved`).

Word times come from the alignment to production, never from Nemotron's CTC
timestamps. Each guarded result keeps the raw text's tag and a `guard` report
(flags, clips and tries, spans with their action, filled words, retry wall time,
residual runs). `gate0.py score` shows a **Filled from prod** column, so a pass
that leans on fills is visible; score the raw and the guarded tag side by side.

```bash
# On the GPU host with nemo-speech serve running, after run.py wrote results/<tag>/:
python guard.py --manifest g0/manifest.json --results g0/results --tag nemotron+lex@w300 \
    --ref-dir g0/prod           # writes results/nemotron+lex@w300+guard/
python guard.py ... --offline   # detection and fills only, no retries (anywhere)
```

`run.py` abandons a Nemotron request after `--request-timeout` seconds (default
30 + 0.1 × the window's seconds, about ten times the measured latency) and sends it
again, up to `--request-attempts` times, so one stalled window cannot hold a run.

## Workflow

```bash
# 1. Anywhere with ffmpeg and the books share (stdlib Python only).
python bench/asr/prepare.py --books-mount /mnt/tank-hdd/media/books --work work/ --set core

# 2. Production's transcripts for the same clips, one row per query.
python bench/asr/import_prod.py --manifest work/manifest.json --out work/results/prod-parakeet-tdt-1.1b \
  --psql "kubectl -n earmark exec -i earmark-pg-1 -c postgres -- psql -U postgres -d earmark"

# 3. On the GPU host, once per model (see "Running on desktop-2").
python run.py --manifest work/manifest.json --out work/results \
  --backend nemo --model nvidia/parakeet-tdt-0.6b-v2 --tag parakeet-0.6b-v2

# 4. Anywhere: score every results/<tag>/ against the references.
python bench/asr/score.py --manifest work/manifest.json --results work/results --out work/report
```

`score.py` writes `report.md`, `report.json` and `diff.html`. All models are scored over
the same reference range per clip, which is the intersection of what each one aligned
to. Audible credits and chapter announcements fall outside it and are counted
separately as `unaligned_hyp_words`.
A passage a model skips mid-clip still counts: the aligner keeps both sides of the
skip and aligns the skipped reference words as deletions. Gaps too large for exact
alignment are paired word by word instead; they are counted per clip as `coarse_gaps`
(report.json) and listed in report.md.

## Backends

| `--backend` | Models | Default window | Bias with `--bias names` |
|---|---|---|---|
| `nemo` | parakeet-tdt-0.6b-v2/v3, parakeet-tdt-1.1b, parakeet-ctc-*, canary-1b-v2 | 300 s | GPU-PB boosting tree, the same recipe as the production runner (key-phrases file, `depth_scaling` 2.0, `--bias-alpha` 2.5) |
| `salm` | canary-qwen-2.5b | 38 s | names in the prompt |
| `granite` | granite-speech-4.1-2b, granite-speech-5.0-2b | 60 s | `Keywords: …`, as on the model card |
| `qwen3` | Qwen3-ASR-1.7B (`qwen-asr` 0.0.6) | 300 s | `context=` (one string, sent as the system message) |
| `nemotron` | Nemotron 3.5 Transcribe 30B-A4B (NVFP4 GGUF) through a running `nemo-speech serve` (NeMo-Speech.cpp) | 1200 s | `Context terms: …` in the instruction |

Every model is cut at the same places: silence midpoints from `prepare.py`, packed up
to the window length. Differences in the results therefore come from the model, not
from the cuts.

`--bias names` feeds a model the reference's own proper nouns, the top `--bias-top`
(default 60) per book. That is an **oracle**. It measures the most that a good per-book
name list could buy. It does not measure what earmark's `book_metadata.bias_terms`
would give: those are author, narrator and title tokens, and contain no character
names.

## Running on desktop-2

There is no SSH and no hand-installs; ansible only, with the user's OK for each GPU
run.

- **GPU.** Hold the ASR tenant first with `POST http://127.0.0.1:48750/units/earmark-asr/stop`,
  then release it with `/start`. `start` returns 409 while a game runs, and games always
  win. The stop call can outlast a short client timeout and still complete, so treat the
  unit as held from the moment you send it: always send `/start` in a `finally`, even
  when `/stop` errored.
- **Existing venvs** cover most backends without installing anything. Run `run.py` with
  their `python.exe`, read-only:
  - `nemo` → production's `C:\Program Files\earmark-asr\venv` (NeMo 2.7.3).
  - `granite` → `C:\Program Files\earmark-asr-pilot\venv-granite`.
  - `salm` → the pilot's `venv-canary`, which the pilot cleanup removed; rebuild it before
    running canary-qwen again.
- **`qwen3` and `nemotron`** need the runtimes from the homelab-ansible role
  `asr_bench_windows` (jedwards1230/homelab-ansible#482):
  - `C:\Program Files\earmark-bench\venv-qwen3` (torch cu130 + `qwen-asr`), with Qwen weights in
    `C:\ProgramData\earmark-bench\hf`;
  - NeMo-Speech.cpp under `C:\Program Files\earmark-bench\nemo-speech`, with the two Nemotron
    GGUFs in `C:\ProgramData\earmark-bench\models\nemotron-3.5-transcribe`.

  For `nemotron`, start `nemo-speech serve --asr-model <NVFP4.gguf> --host 127.0.0.1 --port 8080`
  first. `run.py` talks to it over HTTP, so any venv with numpy can drive it. Each result
  keeps the server's `finish_reason` and token `usage` per window in `window_meta`.
  `--instruction`, `--temperature` and `--seed` change the request for retry and prompt
  experiments; the defaults are the instruction above and greedy decoding.
- **Audio.** The work dir (`core` is ~520 MB of 16 kHz WAV) is copied over with
  `win_copy`. `run.py` reads WAV with the stdlib, so no backend venv needs an audio
  library.

## Tests

```bash
python -m pytest bench/asr/test_bench.py -v   # stdlib only; also run in CI
```
