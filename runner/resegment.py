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
<id>.json before it is updated, so a write can be undone by hand.

When a row's words change, its raw_text is rebuilt the way the runner builds it
(the segment texts joined by single spaces), but only if the stored raw_text is
exactly that form of the old segments; any other form is kept and reported
(raw_text_action "kept_not_runner_form").

Rows are left alone and reported when re-segmenting could lose something:
  held_textless  a segment has text but no words[] (its text would be dropped)
  held_text_mismatch  a segment's text is not the join of its words (the
                 runner never writes one; re-segmenting would replace that text)
  held_empty     the result would be empty (stored words[] missing)
  held_decided   the row has accepted/applied findings: the re-embed changes its
                 chunk text, which retires those corrections as stale
                 (chunk_changed, terminal) and reanchor does not restore them
                 (CONTRACT §2.17). --allow-decided writes them anyway.
  held_tail_findings  the re-embed would produce fewer chunks and a PROPOSED
                 finding sits in the dropped tail: the prune retires it as
                 stale (terminal), and reanchor only reads proposed and
                 unanchorable findings, so it would be lost.
The UPDATE re-checks both, so a finding decided or proposed mid-run holds the
row too (held_at_write).

The chunk count a rewrite re-embeds into comes from the Go chunker (real
tokenizer), so the precise procedure is two dry runs:

    python3 resegment.py --emit-segments /tmp/reseg-new.jsonl
    earmark chunk-count < /tmp/reseg-new.jsonl > /tmp/reseg-counts.jsonl
    python3 resegment.py --chunk-counts /tmp/reseg-counts.jsonl --report /tmp/reseg.jsonl
    python3 resegment.py --chunk-counts /tmp/reseg-counts.jsonl --apply --backup-dir DIR

Without --chunk-counts the hold uses a lower bound on the new count (the chunk
holding the first changed segment survives), which holds more rows than needed
but never fewer.

After --apply, rebuild the embedding chunks of the rewritten transcripts (Go
service, in-cluster), then re-anchor their proposed findings:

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


def _word_key(w: dict[str, Any]) -> tuple[Any, ...]:
    # src: the Nemotron guard's marker on words filled from the parakeet
    # reference ("ref"); part of the content so losing it counts as a change.
    return (
        w.get("word", ""),
        float(w.get("start", 0.0)),
        float(w.get("end", 0.0)),
        w.get("src"),
    )


def segment_content(
    segments: list[dict[str, Any]],
) -> list[tuple[tuple[Any, ...], ...]]:
    """Each segment's words as (word, start, end, src) tuples: what a row says.

    Ignores representation details that resegment_existing normalizes (int vs
    float seconds, key order, a missing score), so a row that only differs in
    those is not rewritten.
    """
    return [tuple(_word_key(w) for w in seg.get("words") or []) for seg in segments]


def flat_words(segments: list[dict[str, Any]]) -> list[tuple[Any, ...]]:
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
    return " ".join((seg.get("text") or "").strip() for seg in segments)


def raw_text_plan(
    old_raw_text: str,
    old: list[dict[str, Any]],
    new: list[dict[str, Any]],
) -> tuple[str, str | None]:
    """(raw_text_action, new raw_text or None) for a row whose words change.

    Rebuild only when the stored raw_text is exactly the runner's form of the
    old segments; any other form (e.g. a legacy stitched text, or the word-join
    fallback) is kept, so nothing is overwritten that the segments cannot
    reproduce.
    """
    if old_raw_text == raw_text_of(old):
        return "rebuild", raw_text_of(new)
    return "kept_not_runner_form", None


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


# A finding addressed to a chunk at index >= keep, resolved the way the Go prune
# resolves it (lockTailFindingsSQL / pruneChunksSQL, internal/db): by
# chunk_index when it has one, by chunk_id otherwise. Two %s params, both keep.
TAIL_MATCH = (
    "(f.chunk_index >= %s OR (f.chunk_index IS NULL AND f.chunk_id IN ("
    "SELECT c.id FROM transcript_chunks c "
    "WHERE c.transcript_id = f.transcript_id AND c.chunk_index >= %s)))"
)


def first_changed_start(
    old: list[dict[str, Any]], new: list[dict[str, Any]]
) -> float | None:
    """Start time of the first segment whose content differs, or None.

    Every chunk that starts before this point is rebuilt byte-identical, and the
    chunk holding it still exists after the rewrite, so a re-embed leaves at
    least (index of that chunk + 1) chunks.
    """
    oc, nc = segment_content(old), segment_content(new)
    for i in range(max(len(oc), len(nc))):
        if i >= len(oc) or i >= len(nc) or oc[i] != nc[i]:
            seg = old[i] if i < len(old) else new[i]
            return float(seg.get("start", 0.0))
    return None


def load_chunk_counts(path: str) -> dict[str, int]:
    """id -> chunk count, from `earmark chunk-count` output (JSON lines)."""
    counts: dict[str, int] = {}
    with open(path, encoding="utf-8") as f:
        for line in f:
            if line.strip():
                r = json.loads(line)
                counts[r["id"]] = int(r["chunks"])
    return counts


def write_landed(conn: Any, tid: str, new_segments: list[dict[str, Any]]) -> bool | None:
    """After a failed UPDATE: True if the row holds the new segments anyway (the
    server committed, then the connection failed), False if not, None if that
    cannot be checked."""
    try:
        with conn.cursor() as c:
            c.execute(
                "SELECT segments = %s::jsonb FROM transcripts WHERE id = %s",
                (json.dumps(new_segments), tid),
            )
            row = c.fetchone()
        return bool(row[0]) if row else False
    except Exception:  # the connection is gone too
        return None


def textless_segments(segments: list[dict[str, Any]]) -> int:
    """Segments that carry text but no words[] (CONTRACT §1.2 allows words: []).

    Re-segmenting rebuilds text from words only, so such a segment's text
    would be dropped silently.
    """
    return sum(
        1 for seg in segments if (seg.get("text") or "").strip() and not seg.get("words")
    )


def text_mismatch_segments(segments: list[dict[str, Any]]) -> int:
    """Segments with words whose text is not the join of those words.

    The runner builds a segment's text as its words joined by spaces, so a row
    it produced never has one. Re-segmenting rebuilds text from words, so any
    text the words do not say would be lost.
    """
    return sum(
        1
        for seg in segments
        if seg.get("words")
        and (seg.get("text") or "").strip()
        != " ".join(w.get("word", "") for w in seg["words"]).strip()
    )


def resegment_row(
    segments: list[dict[str, Any]],
) -> tuple[str, list[dict[str, Any]] | None, dict[str, Any] | None]:
    """Re-segment one stored row: (status, new segments, stats).

    status is one of:
      "changed"        — its content changes; new segments and stats are set.
      "unchanged"      — it already is what the runner produces (idempotent no-op).
      "held_empty"     — the result would be empty: the guard against
                         overwriting a non-empty transcript whose words[] are missing.
      "held_textless"  — a segment has text but no words, which re-segmenting
                         would drop; left for a human to look at.
      "held_text_mismatch" — a segment's text is not the join of its words, so
                         re-segmenting would replace it; left for a human too.
    """
    if textless_segments(segments):
        return "held_textless", None, None
    if text_mismatch_segments(segments):
        return "held_text_mismatch", None, None
    new_segments = runner.resegment_existing(segments)
    if not new_segments and segments:
        return "held_empty", None, None
    if not content_changed(segments, new_segments):
        return "unchanged", None, None
    return "changed", new_segments, diff_stats(segments, new_segments)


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
        "--emit-segments",
        help="write each content-changed row's new segments here as JSON lines "
        "({id, segments}), the input of `earmark chunk-count`",
    )
    ap.add_argument(
        "--chunk-counts",
        help="`earmark chunk-count` output for those rows: the exact chunk count "
        "each rewrite re-embeds into. Without it, a conservative lower bound is used",
    )
    ap.add_argument(
        "--allow-decided",
        action="store_true",
        help="also rewrite rows with accepted/applied findings (their corrections "
        "go stale on the re-embed; default: hold those rows)",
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

    # Every statement is bounded and autocommits: no transaction stays open
    # across the scan, and each row's UPDATE is committed on its own, right
    # after its backup is written, so a backup file always means a committed
    # write (or none, when the UPDATE fails and the file is removed). The dry
    # run is a read-only session that cannot write even by mistake.
    conn = psycopg2.connect(dsn, options="-c statement_timeout=60000")
    conn.set_session(readonly=not args.apply, autocommit=True)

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

    chunk_counts = load_chunk_counts(args.chunk_counts) if args.chunk_counts else {}

    stack = contextlib.ExitStack()
    report = (
        stack.enter_context(open(args.report, "w", encoding="utf-8"))
        if args.report
        else None
    )
    emit = (
        stack.enter_context(open(args.emit_segments, "w", encoding="utf-8"))
        if args.emit_segments
        else None
    )

    total = changed = writable = written = raw_text_kept = 0
    held: dict[str, int] = {}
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
        status, new_segments, stats = resegment_row(segments)
        if status != "changed":
            seg_after += len(segments)
            held[status] = held.get(status, 0) + 1
            if status in ("held_textless", "held_text_mismatch"):
                print(
                    f"WARNING {tid}: {status}: {textless_segments(segments)} segment(s) "
                    f"with text but no words, {text_mismatch_segments(segments)} whose "
                    "text is not their words; row left alone",
                    file=sys.stderr,
                )
                if report is not None:
                    report.write(json.dumps({"id": tid, "file_path": file_path,
                                             "status": status}) + "\n")
            continue
        assert new_segments is not None and stats is not None
        seg_after += len(new_segments)
        changed += 1
        if emit is not None:
            emit.write(json.dumps({"id": tid, "segments": new_segments}) + "\n")
        kinds[stats["kind"]] += 1
        words_removed += stats["words_removed"]
        backsteps_left += stats["backsteps_after"]
        if stats["backsteps_after"]:
            print(
                f"WARNING {tid}: {stats['backsteps_after']} time backstep(s) "
                "remain after re-segmenting",
                file=sys.stderr,
            )

        # Rewritten segments change the chunk text, so a re-embed retires the
        # row's accepted/applied corrections as stale (chunk_changed), which is
        # terminal, and reanchor does not bring decided findings back
        # (CONTRACT §2.17). Such rows are held unless --allow-decided.
        rcur.execute(
            "SELECT count(*) FROM transcript_findings "
            "WHERE transcript_id = %s::uuid AND patch_state IN ('accepted', 'applied')",
            (tid,),
        )
        stats["decided_findings"] = rcur.fetchone()[0]

        # A re-embed into FEWER chunks retires every proposed finding addressed
        # to the dropped tail as stale (InsertChunks' prune, CONTRACT §2.17) —
        # terminal, and reanchor only reads proposed/unanchorable, so they are
        # lost. keep = the chunk count the rewrite re-embeds into: exact from
        # --chunk-counts, else a lower bound (every chunk before the first
        # changed segment is rebuilt identically, and the chunk holding it
        # survives). Findings at chunk_index >= keep hold the row.
        if tid in chunk_counts:
            keep = chunk_counts[tid]
            stats["tail_bound"] = "exact"
        else:
            rcur.execute(
                "SELECT coalesce(max(chunk_index) FILTER (WHERE start_sec <= %s), 0) "
                "FROM transcript_chunks WHERE transcript_id = %s::uuid",
                (first_changed_start(segments, new_segments) or 0.0, tid),
            )
            keep = rcur.fetchone()[0] + 1
            stats["tail_bound"] = "lower_bound"
        stats["chunks_kept_at_least"] = keep
        rcur.execute(
            "SELECT count(*) FROM transcript_findings f WHERE f.transcript_id = %s::uuid "
            "AND f.patch_state = 'proposed' AND " + TAIL_MATCH,
            (tid, keep, keep),
        )
        stats["tail_proposed_findings"] = rcur.fetchone()[0]

        # raw_text is rebuilt only where the words change AND the stored value
        # is exactly the runner's form of the old segments; any other form
        # (e.g. the legacy stitched text) is kept and flagged for review.
        new_raw_text = None
        if stats["kind"] == "words":
            rcur.execute("SELECT raw_text FROM transcripts WHERE id = %s", (tid,))
            old_raw_text = rcur.fetchone()[0]
            stats["raw_text_chars_before"] = len(old_raw_text)
            action, new_raw_text = raw_text_plan(old_raw_text, segments, new_segments)
            stats["raw_text_action"] = action
            if new_raw_text is not None:
                stats["raw_text_chars_after"] = len(new_raw_text)
            else:
                raw_text_kept += 1
        else:
            stats["raw_text_action"] = "unchanged"

        status = "changed"
        if stats["decided_findings"] and not args.allow_decided:
            status = "held_decided"
        elif stats["tail_proposed_findings"]:
            status = "held_tail_findings"
        if status == "changed":
            writable += 1
        else:
            held[status] = held.get(status, 0) + 1
        stats["status"] = status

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
            report.flush()

        if args.apply and status == "changed":
            backup = os.path.join(args.backup_dir, f"{tid}.json")
            with open(backup, "w", encoding="utf-8") as f:
                rcur.execute("SELECT raw_text FROM transcripts WHERE id = %s", (tid,))
                json.dump({"id": tid, "segments": segments, "raw_text": rcur.fetchone()[0]}, f)
            # Re-check at write time: a proposed finding added to the dropped
            # tail since the count above, or a decision committed since (e.g. a
            # concurrent decide --yes), makes the UPDATE a no-op.
            guard = (
                " AND NOT EXISTS (SELECT 1 FROM transcript_findings f "
                "WHERE f.transcript_id = transcripts.id AND f.patch_state = 'proposed' "
                "AND " + TAIL_MATCH + ")"
            )
            params: list[Any] = [keep, keep]
            if not args.allow_decided:
                guard += (
                    " AND NOT EXISTS (SELECT 1 FROM transcript_findings f "
                    "WHERE f.transcript_id = transcripts.id "
                    "AND f.patch_state IN ('accepted', 'applied'))"
                )
            try:
                if new_raw_text is not None:
                    wcur.execute(
                        "UPDATE transcripts SET segments = %s, raw_text = %s WHERE id = %s"
                        + guard,
                        (json.dumps(new_segments), new_raw_text, tid, *params),
                    )
                else:
                    wcur.execute(
                        "UPDATE transcripts SET segments = %s WHERE id = %s" + guard,
                        (json.dumps(new_segments), tid, *params),
                    )
            except Exception:
                # Autocommit: the server may have committed before the
                # connection failed. Drop the backup only when the row is
                # known NOT to hold the new segments; otherwise it may be the
                # only copy of what was there.
                landed = write_landed(conn, tid, new_segments)
                if landed is False:
                    os.remove(backup)
                    print(f"ERROR {tid}: UPDATE failed, row unchanged; "
                          f"{written} row(s) written before it", file=sys.stderr)
                else:
                    state = "was written" if landed else "may have been written"
                    print(f"ERROR {tid}: UPDATE raised but the row {state}; backup kept "
                          f"at {backup}; {written} row(s) written before it", file=sys.stderr)
                conn.close()
                stack.close()
                raise
            if wcur.rowcount == 0:
                held["held_at_write"] = held.get("held_at_write", 0) + 1
                writable -= 1
                os.remove(backup)
                print(f"WARNING {tid}: a decided or tail finding appeared since the "
                      "dry check; not written", file=sys.stderr)
                if report is not None:
                    # Supersedes this row's "changed" line above.
                    report.write(json.dumps({"id": tid, "file_path": file_path,
                                             "status": "held_at_write"}) + "\n")
                    report.flush()
                continue
            written += 1

    conn.close()
    stack.close()

    mode = "APPLY" if args.apply else "DRY-RUN"
    avg_before = seg_before / total if total else 0
    avg_after = seg_after / total if total else 0
    # changed: rows whose content would change. writable: those not held at
    # the dry check or by the UPDATE's guard.
    print(
        f"[{mode}] transcripts={total} changed={changed} "
        f"(words={kinds['words']} boundaries_only={kinds['boundaries']}) "
        f"writable={writable} "
        f"words_removed={words_removed} backsteps_left={backsteps_left} "
        f"raw_text_kept={raw_text_kept} written={written} "
        f"not_written={json.dumps(held, sort_keys=True)} "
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
