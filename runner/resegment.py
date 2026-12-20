#!/usr/bin/env python3
"""
One-off backfill: re-segment existing transcripts from their stored per-word
timestamps, WITHOUT re-running ASR.

Transcripts produced before fine-grained segmentation store one ~600 s segment
per transcription window (NeMo Parakeet-TDT emits exactly one segment per
transcribe() call). The accurate per-word timestamps are, however, already
persisted in each segment's words[] array, so we can rebuild sentence-sized
segments offline — no GPU, no re-transcription. See CONTRACT §1.2.1.

This reuses runner.resegment_existing (the same _words_to_segments path the live
runner now uses), so backfilled transcripts match freshly-produced ones. That
path also normalizes the word stream (sort by time, drop window-seam and exact
duplicate words), so the same backfill repairs legacy rows whose words[] still
carry a duplicated window overlap (jedwards1230/earmark#265).

A row counts as changed when its CONTENT differs — the (word, start, end) of
every word, segment by segment — not when its segment count does: a seam
duplicate can be removed without changing how many segments there are.

Unlike the runner (which reaches earmark only through its HTTP API), this tool
connects to Postgres directly: set DATABASE_URL and install its one extra
dependency first:

    pip install -r requirements-resegment.txt   # psycopg2-binary

Usage (from runner/, in a venv with the runner's dependencies):

    python3 resegment.py --report /tmp/reseg.jsonl      # DRY RUN — read-only session, no writes
    python3 resegment.py --apply --backup-dir /tmp/reseg-backup --limit 5   # smoke-test on 5 rows
    python3 resegment.py --apply --backup-dir /tmp/reseg-backup             # write every changed row

The dry run is the default and runs in a read-only session. --apply needs
--backup-dir: each row's stored segments and raw_text are written there as
<id>.json before it is updated, so a write can be undone by hand. When a row's
words change, its raw_text is rebuilt the way the runner builds it (the segment
texts joined by single spaces), so full-text search loses the duplicate too.

After --apply, rebuild the embedding chunks of the rewritten transcripts (Go
service, in-cluster), then re-anchor their findings to the new chunks:

    earmark requeue --reembed "<file path>" --yes     # per rewritten file
    earmark reanchor --book "<file path>" --yes

The backfill is idempotent (re-segmenting already-fine segments reproduces them)
and only writes rows whose content actually changed.
"""

from __future__ import annotations

import argparse
import contextlib
import itertools
import json
import os
import sys
import time
from typing import Any

import runner  # reuse resegment_existing / _words_to_segments


def _word_key(w: dict[str, Any]) -> tuple[str, float, float]:
    return (
        w.get("word", ""),
        float(w.get("start", 0.0)),
        float(w.get("end", 0.0)),
    )


def segment_content(
    segments: list[dict[str, Any]],
) -> list[tuple[tuple[str, float, float], ...]]:
    """Each segment's words as (word, start, end) tuples: what a row says.

    Ignores representation details that resegment_existing normalizes (int vs
    float seconds, key order, a missing score), so a row that only differs in
    those is not rewritten.
    """
    return [tuple(_word_key(w) for w in seg.get("words") or []) for seg in segments]


def flat_words(segments: list[dict[str, Any]]) -> list[tuple[str, float, float]]:
    """Every word of every segment, in storage order."""
    return [k for seg in segment_content(segments) for k in seg]


def content_changed(old: list[dict[str, Any]], new: list[dict[str, Any]]) -> bool:
    """True when re-segmenting changes the words or how they are grouped."""
    return segment_content(old) != segment_content(new)


def count_backsteps(segments: list[dict[str, Any]]) -> int:
    """Words whose start precedes the previous word's start, in storage order.

    A clean transcript has none; a window-seam duplicate shows up as one
    backstep where the repeated passage jumps back to its first copy's times.
    """
    starts = [k[1] for k in flat_words(segments)]
    return sum(1 for a, b in itertools.pairwise(starts) if b < a)


def count_exact_duplicates(segments: list[dict[str, Any]]) -> int:
    """Words repeating an earlier (word, start, end) exactly."""
    words = flat_words(segments)
    return len(words) - len(set(words))


def raw_text_of(segments: list[dict[str, Any]]) -> str:
    """raw_text as the runner builds it from segments (runner.transcribe)."""
    return " ".join(seg["text"].strip() for seg in segments)


def diff_stats(old: list[dict[str, Any]], new: list[dict[str, Any]]) -> dict[str, Any]:
    """The per-row numbers the dry-run report carries."""
    wb, wa = flat_words(old), flat_words(new)
    return {
        "words_before": len(wb),
        "words_after": len(wa),
        "words_removed": len(wb) - len(wa),
        "segments_before": len(old),
        "segments_after": len(new),
        "dup_words_before": count_exact_duplicates(old),
        "dup_words_after": count_exact_duplicates(new),
        "backsteps_before": count_backsteps(old),
        "backsteps_after": count_backsteps(new),
        # "words": the word stream itself changes (duplicates dropped, order
        # fixed); "boundaries": same words, regrouped into different segments.
        "kind": "words" if wb != wa else "boundaries",
    }


def resegment_row(
    segments: list[dict[str, Any]],
) -> tuple[list[dict[str, Any]], dict[str, Any]] | None:
    """Re-segment one stored row: (new segments, stats) when it would change.

    None means leave the row alone: either its content is already what the
    runner produces (an idempotent no-op), or the result would be empty — the
    guard against overwriting a non-empty transcript whose words[] are missing.
    """
    new_segments = runner.resegment_existing(segments)
    if not new_segments and segments:
        return None
    if not content_changed(segments, new_segments):
        return None
    return new_segments, diff_stats(segments, new_segments)


def main() -> int:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    ap.add_argument(
        "--apply",
        action="store_true",
        help="write the new segments (default: dry run, read-only session)",
    )
    ap.add_argument(
        "--backup-dir",
        help="with --apply (required): save each row's old segments + raw_text "
        "here as <id>.json before updating it",
    )
    ap.add_argument(
        "--report",
        help="write one JSON line per changed transcript to this file",
    )
    ap.add_argument(
        "--limit",
        type=int,
        default=0,
        help="process at most N transcripts (0 = all)",
    )
    ap.add_argument(
        "--ids-file",
        help="only these transcript ids (one per line), e.g. from a dry-run report",
    )
    ap.add_argument(
        "--sleep",
        type=float,
        default=0.05,
        help="seconds to pause between rows, to spare the database (default 0.05)",
    )
    ap.add_argument(
        "--commit-every",
        type=int,
        default=100,
        help="commit after this many writes (only with --apply)",
    )
    args = ap.parse_args()

    dsn = os.environ.get("DATABASE_URL")
    if not dsn:
        print("DATABASE_URL is required", file=sys.stderr)
        return 2
    if args.apply and not args.backup_dir:
        print("--apply requires --backup-dir", file=sys.stderr)
        return 2
    if args.backup_dir:
        os.makedirs(args.backup_dir, exist_ok=True)

    import psycopg2  # type: ignore[import]  # only this tool needs it

    # Every statement is bounded. The dry run is a read-only session that
    # cannot write even by mistake, and autocommits so no snapshot is held
    # open across the whole scan.
    conn = psycopg2.connect(dsn, options="-c statement_timeout=60000")
    conn.set_session(readonly=not args.apply, autocommit=not args.apply)

    # IDs are tiny; fetch them up front so writes don't disturb a server-side
    # read cursor. The (large) segments JSONB is fetched one row at a time.
    with conn.cursor() as c:
        c.execute("SELECT id::text FROM transcripts ORDER BY created_at")
        ids = [r[0] for r in c.fetchall()]
    if args.ids_file:
        with open(args.ids_file, encoding="utf-8") as f:
            wanted = {line.strip() for line in f if line.strip()}
        ids = [i for i in ids if i in wanted]
    if args.limit:
        ids = ids[: args.limit]

    stack = contextlib.ExitStack()
    report = (
        stack.enter_context(open(args.report, "w", encoding="utf-8"))
        if args.report
        else None
    )

    total = changed = written = skipped_empty = 0
    kinds = {"words": 0, "boundaries": 0}
    words_removed = backsteps_left = 0
    seg_before = seg_after = 0

    rcur = conn.cursor()
    wcur = conn.cursor()
    for n, tid in enumerate(ids):
        if args.sleep and n:
            time.sleep(args.sleep)
        rcur.execute(
            "SELECT segments, file_path, created_at, job_id::text "
            "FROM transcripts WHERE id = %s",
            (tid,),
        )
        row = rcur.fetchone()
        if row is None:
            continue
        segments, file_path, created_at, job_id = row
        if isinstance(segments, str):
            segments = json.loads(segments)

        total += 1
        seg_before += len(segments)
        planned = resegment_row(segments)
        if planned is None:
            seg_after += len(segments)
            if segments and not flat_words(segments):
                skipped_empty += 1  # the empty-result guard held the row back
            continue
        new_segments, stats = planned
        seg_after += len(new_segments)
        changed += 1
        kinds[stats["kind"]] += 1
        words_removed += stats["words_removed"]
        backsteps_left += stats["backsteps_after"]
        if stats["backsteps_after"]:
            print(
                f"WARNING {tid}: {stats['backsteps_after']} time backstep(s) "
                "remain after re-segmenting",
                file=sys.stderr,
            )

        new_raw_text = None
        if stats["kind"] == "words":
            rcur.execute("SELECT raw_text FROM transcripts WHERE id = %s", (tid,))
            old_raw_text = rcur.fetchone()[0]
            new_raw_text = raw_text_of(new_segments)
            stats["raw_text_chars_before"] = len(old_raw_text)
            stats["raw_text_chars_after"] = len(new_raw_text)
            stats["raw_text_was_runner_form"] = old_raw_text == raw_text_of(segments)

        if report is not None:
            # Context for the operator: is this the file's only transcript, and
            # what does a re-embed / re-anchor of it touch? Small aggregates only.
            rcur.execute(
                "SELECT (SELECT count(*) FROM transcripts WHERE file_path = %s), "
                "(SELECT status FROM transcription_jobs WHERE id = %s::uuid), "
                "(SELECT count(*) FROM transcript_chunks WHERE transcript_id = %s::uuid), "
                "(SELECT count(*) FROM transcript_findings WHERE transcript_id = %s::uuid "
                "   AND patch_state <> 'superseded')",
                (file_path, job_id, tid, tid),
            )
            n_for_file, job_status, n_chunks, n_findings = rcur.fetchone()
            report.write(
                json.dumps(
                    {
                        "id": tid,
                        "file_path": file_path,
                        "book": os.path.dirname(file_path),
                        "created_at": created_at.isoformat() if created_at else None,
                        "transcripts_for_file": n_for_file,
                        "job_status": job_status,
                        "chunks": n_chunks,
                        "live_findings": n_findings,
                        **stats,
                    }
                )
                + "\n"
            )

        if args.apply:
            with open(
                os.path.join(args.backup_dir, f"{tid}.json"), "w", encoding="utf-8"
            ) as f:
                rcur.execute("SELECT raw_text FROM transcripts WHERE id = %s", (tid,))
                json.dump({"id": tid, "segments": segments, "raw_text": rcur.fetchone()[0]}, f)
            if new_raw_text is not None:
                wcur.execute(
                    "UPDATE transcripts SET segments = %s, raw_text = %s WHERE id = %s",
                    (json.dumps(new_segments), new_raw_text, tid),
                )
            else:
                wcur.execute(
                    "UPDATE transcripts SET segments = %s WHERE id = %s",
                    (json.dumps(new_segments), tid),
                )
            written += 1
            if written % args.commit_every == 0:
                conn.commit()

    if args.apply:
        conn.commit()
    conn.close()
    stack.close()

    mode = "APPLY" if args.apply else "DRY-RUN"
    avg_before = seg_before / total if total else 0
    avg_after = seg_after / total if total else 0
    print(
        f"[{mode}] transcripts={total} changed={changed} "
        f"(words={kinds['words']} boundaries_only={kinds['boundaries']}) "
        f"words_removed={words_removed} backsteps_left={backsteps_left} "
        f"written={written} skipped_empty_guard={skipped_empty} "
        f"avg_segments {avg_before:.1f} -> {avg_after:.1f}"
    )
    if not args.apply and changed:
        print(
            "re-run with --apply --backup-dir DIR to write; then per rewritten file: "
            'earmark requeue --reembed "<file path>" --yes && '
            'earmark reanchor --book "<file path>" --yes'
        )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
