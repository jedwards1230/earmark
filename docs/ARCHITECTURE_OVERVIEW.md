# Architecture Overview

earmark is the search/knowledge layer over an audiobook library. It does **no transcription** — an external Python ASR runner on the GPU host handles that. earmark enqueues work, processes results, and serves search.

## Data Flow

```
NFS audiobooks (read-only)
        │
        ▼
  Go monitor
  (walks BOOKS_DIR, SHA-256 dedup)
        │ INSERT pending rows
        ▼
  transcription_jobs   ←──────────────────────────────┐
        │                                              │
        │ SELECT … FOR UPDATE SKIP LOCKED              │ heartbeat / mark done/failed
        ▼                                              │
  Python ASR runner (GPU host, CUDA)               │
  configured via ASR_SERVERS                           │
  reads audio over NFS                                │
        │ POST transcript (segments JSONB) via API    │
        └────────────────────────────────────────────→┘
                                          ▼
                                   Go embed worker
                          (polls done jobs with no chunks)
                          chunks by token → Ollama nomic-embed-text
                                          │
                                          ▼
                                  transcript_chunks
                                  VECTOR(768), HNSW index
                                          │
                                          ▼
                                  Go MCP server (:8081/mcp)
                                  + status dashboard (/)
```

## Components

### monitor (`internal/monitor`)

Walks `BOOKS_DIR` on NFS. For each audio file not yet in the DB, computes a SHA-256 and inserts a `pending` row into `transcription_jobs`. Also upserts `book_metadata` (title/author from path or Audiobookshelf API). Deduplication is by checksum — the same file imported twice produces one job.

The walk runs at startup **and on a recurring ticker** (`SCAN_INTERVAL`, default `1h`; `0` disables). The recurring walk is not an optimization — it is the only reliable discovery path for a library on NFS: the fsnotify watch the monitor also keeps only fires for writes made through this pod's own kernel, so a book written directly on the file server, or by any other NFS client, raises no event. Already-queued `file_path`s are skipped without re-hashing, so a re-walk is metadata-only.

### Python ASR runner (external, GPU host)

One or more Python runners on GPU hosts (configured via `ASR_SERVERS`; current default: NeMo Parakeet-TDT-0.6b-v3 on a CUDA host). Each runner talks only to the earmark HTTP API (`EARMARK_API_URL` + `EARMARK_RUNNER_TOKEN`, `/api/v1/asr/*`, CONTRACT §2.12.3) and exits at startup if either is unset. It claims `pending` `transcription_jobs` rows through the API (the server runs the atomic `FOR UPDATE SKIP LOCKED` claim), transcribes audio from the books share (NFS on Linux, SMB/UNC on a Windows runner), and posts the result, which the server stores as a structured `transcripts` row (segments as JSONB with word-level timestamps). Sends a heartbeat every 60s while running; the Go service resets stale claims after 30m. The runner honors the `runner_control` row (pause / bounded run), read through the API, and a local busy-flag file (`RUNNER_BUSY_FLAG_PATH`, default `/tmp/earmark-asr-busy`) for GPU-contention gating. ASR backend family, runtime, and applied capabilities are recorded in `run_metrics` (CONTRACT §2.13, §1.5).

### embed worker (`internal/worker`)

Polls for `done` transcript jobs that have no corresponding `transcript_chunks`. Reads the segments JSONB, splits into 512-token chunks (64-token overlap), calls Ollama (`nomic-embed-text`, 768-dim, OpenAI-compatible API) for embeddings, and inserts rows into `transcript_chunks`. Writes telemetry to `run_metrics` (best-effort).

### database — CNPG Postgres (`earmark-pg`)

PostgreSQL 16 with **pgvector** and **pg_trgm**. Three core tables:

| Table | Purpose |
|-------|---------|
| `transcription_jobs` | Job queue: `pending → claimed → done/failed`. Dedup by SHA-256. |
| `transcripts` | Full structured output from the ASR runner. `segments` JSONB with timestamps; `raw_text` for FTS. |
| `transcript_chunks` | Embedding/search units. `VECTOR(768)`, HNSW index for ANN; btree on `file_path` for exact scoped search. |

Supporting tables: `book_metadata` (title/author/bias terms per book directory), `run_metrics` (per-job telemetry), `runner_control` (pause/bounded-run gate).

### MCP server + dashboard (`internal/mcp`)

Streamable-HTTP MCP server on `:8081/mcp`. Status dashboard (htmx, auto-refresh) at `/`. Read-only tools (the correction-review tools are in CONTRACT §2.17):

| Tool | Purpose |
|------|---------|
| `list_books` | Library inventory with per-book progress, duration, word count. `flat` or `tree` format. |
| `show_library` | The library by series, shown to the user in an MCP App. |
| `semantic_search_audiobooks` | Vector cosine similarity search (HNSW or exact scoped). Optional `book` scope, `snippet` excerpt. |
| `text_search_audiobooks` | Trigram keyword search (`pg_trgm`). Hits labelled "ranked by trigram match". |
| `show_passages` | Search hits grouped by book, shown to the user in an MCP App (CONTRACT §2.2.2). |
| `show_transcript` | A transcript opened at a passage for the user to read on from, in an MCP App. |
| `get_transcript` | A track's transcript, paginated: corrected chunks when it has reviewed corrections, else timestamped ASR segments (`corrected` says which). |
| `get_chunk_context` | Neighbouring chunks around a chunk UUID. |

Exposed to AI clients over streamable HTTP at `http://<release>.<namespace>:8081/mcp` — point any MCP client or gateway at it.

### AI endpoint registry (`internal/config`, CONTRACT §2.14)

`AI_ENDPOINTS` + `AI_ROLES` declare named AI service endpoints (Ollama, vLLM, etc.) and bind them to roles (`embeddings`, `eval`, `decide`, `scan`). The embed worker resolves its Ollama endpoint through the `embeddings` role; the eval layer resolves its chat endpoint through the `eval` role; the optional `decide`/`scan` roles name `systemone` endpoints (TypeSafe System One, `internal/systemone`), whose calls go through the pure-function wrapper `internal/fn` and are logged and cached in `fn_calls` (CONTRACT §1.9). When `AI_ENDPOINTS` is unset the legacy `EMBEDDINGS_BASE_URL`/`EMBEDDINGS_MODEL` vars are synthesized into a `_legacy` endpoint. A malformed `AI_ENDPOINTS` is fatal (fail-closed).

### eval layer (`internal/eval`, CONTRACT §2.15)

Read-only LLM-as-judge: reads `transcript_chunks`, calls an OpenAI-compatible chat endpoint (resolved via the `eval` AI role), and records suspected transcription errors as advisory `transcript_findings`. Never edits transcripts — `suggested_correction` is informational only. Run via `earmark eval` (dry-run unless `--write`).

## Deployment

Two Kubernetes Deployments rendered by the in-repo OCI Helm chart (`deploy/helm/earmark/`):

- **ingest**: monitor + embed worker (reads the books volume, writes DB)
- **mcp**: MCP server + dashboard (serves `:8081`)

Both run in the release namespace. Image: `ghcr.io/jedwards1230/earmark`. Python ASR runners are native host services (not K8s pods) — they reach the queue through the runner HTTP API, and are declared in `ASR_SERVERS` for observability.
