"""Align an ASR hypothesis to a (much longer) reference text, stdlib only.

A clip is a few minutes to an hour of a book; the reference is the whole book.
Exact Levenshtein over 40k x 150k words is out of reach in Python, so:

1. anchors: word n-grams that occur exactly once in the reference and once in
   the hypothesis;
2. the longest chain of anchors increasing in both (LIS), which drops chance
   matches and locates the clip inside the book;
3. word-level Levenshtein with backtrace in each gap between chained anchors.

A long skipped passage splits the chain in two long runs; both are kept, so the
skipped reference words between them are aligned as deletions.

Hypothesis words before the first / after the last anchor (Audible credits, a
chapter running past the reference section) are left unaligned and counted
separately; scoring is restricted to a reference range anyway (score.py).
"""

from __future__ import annotations

import bisect
from collections.abc import Sequence
from dataclasses import dataclass
from itertools import pairwise

OK, SUB, DEL, INS = "ok", "sub", "del", "ins"
_MAX_GAP_CELLS = 4_000_000  # ~2000 x 2000 words; bigger gaps use a coarse count


@dataclass(frozen=True)
class Op:
    kind: str            # ok | sub | del | ins
    ref: int | None      # reference token index (None for ins)
    hyp: int | None      # hypothesis token index (None for del)


@dataclass
class Alignment:
    ops: list[Op]
    ref_start: int        # first aligned reference index
    ref_end: int          # one past the last aligned reference index
    hyp_head: int         # unaligned hypothesis words before the first anchor
    hyp_tail: int         # ... and after the last
    anchors: int
    coarse_gaps: int = 0  # gaps too large for exact DP


def _ngrams(words: Sequence[str], n: int) -> dict[tuple[str, ...], int]:
    """n-gram -> position, only for n-grams that occur exactly once."""
    seen: dict[tuple[str, ...], int] = {}
    dup: set[tuple[str, ...]] = set()
    for i in range(len(words) - n + 1):
        g = tuple(words[i:i + n])
        if g in seen:
            dup.add(g)
        else:
            seen[g] = i
    for g in dup:
        del seen[g]
    return seen


def _lis(pairs: list[tuple[int, int]]) -> list[tuple[int, int]]:
    """Longest chain strictly increasing in both coordinates (pairs sorted by h)."""
    tails: list[int] = []      # smallest r ending a chain of each length
    tail_idx: list[int] = []
    prev = [-1] * len(pairs)
    for i, (_, r) in enumerate(pairs):
        k = bisect.bisect_left(tails, r)
        if k == len(tails):
            tails.append(r)
            tail_idx.append(i)
        else:
            tails[k] = r
            tail_idx[k] = i
        prev[i] = tail_idx[k - 1] if k else -1
    out = []
    i = tail_idx[-1] if tail_idx else -1
    while i >= 0:
        out.append(pairs[i])
        i = prev[i]
    return out[::-1]


def _main_run(chain: list[tuple[int, int]], slack: int = 300,
              min_run: int = 8) -> list[tuple[int, int]]:
    """Drop chance anchors far from the clip, keep every real stretch of it.

    The LIS can keep a chance match far from the clip (a phrase repeated in another
    chapter) as long as it is monotonic. Split the chain wherever the reference
    jumps much further than the hypothesis, then keep the largest run plus every
    run of at least ``min_run`` anchors. A chance match is one or two anchors; a
    second long run is the clip resuming after a skipped passage, and joining it
    makes the skipped reference words a gap that the caller aligns as deletions
    (dropping it would shrink the aligned range and hide the skip).
    """
    if not chain:
        return chain
    runs: list[list[tuple[int, int]]] = [[chain[0]]]
    for prev, cur in pairwise(chain):
        dh, dr = cur[0] - prev[0], cur[1] - prev[1]
        if abs(dr - dh) > max(slack, dh):
            runs.append([])
        runs[-1].append(cur)
    main = max(runs, key=len)
    return [a for run in runs if run is main or len(run) >= min_run for a in run]


def levenshtein_ops(ref: Sequence[str], hyp: Sequence[str], r0: int = 0, h0: int = 0) -> list[Op]:
    """Exact word alignment (substitution preferred over del+ins on ties)."""
    n, m = len(ref), len(hyp)
    if n == 0:
        return [Op(INS, None, h0 + j) for j in range(m)]
    if m == 0:
        return [Op(DEL, r0 + i, None) for i in range(n)]
    if n * m > _MAX_GAP_CELLS:
        # Too big for exact DP: pair words by position (an approximation the
        # caller reports via ``coarse_gaps``), still crediting identical words.
        k = min(n, m)
        ops = [Op(OK if ref[i] == hyp[i] else SUB, r0 + i, h0 + i) for i in range(k)]
        ops += [Op(DEL, r0 + i, None) for i in range(k, n)]
        ops += [Op(INS, None, h0 + j) for j in range(k, m)]
        return ops
    prev_row = list(range(m + 1))
    rows = [prev_row]
    for i in range(1, n + 1):
        row = [i] + [0] * m
        ri = ref[i - 1]
        for j in range(1, m + 1):
            row[j] = min(prev_row[j - 1] + (ri != hyp[j - 1]), prev_row[j] + 1, row[j - 1] + 1)
        rows.append(row)
        prev_row = row
    ops: list[Op] = []
    i, j = n, m
    while i > 0 or j > 0:
        if i > 0 and j > 0 and rows[i][j] == rows[i - 1][j - 1] + (ref[i - 1] != hyp[j - 1]):
            ops.append(Op(OK if ref[i - 1] == hyp[j - 1] else SUB, r0 + i - 1, h0 + j - 1))
            i, j = i - 1, j - 1
        elif i > 0 and rows[i][j] == rows[i - 1][j] + 1:
            ops.append(Op(DEL, r0 + i - 1, None))
            i -= 1
        else:
            ops.append(Op(INS, None, h0 + j - 1))
            j -= 1
    return ops[::-1]


def align(ref: Sequence[str], hyp: Sequence[str], n: int = 4) -> Alignment:
    """Locate ``hyp`` inside ``ref`` and align it word by word."""
    if not hyp:
        return Alignment([], 0, 0, 0, 0, 0)
    rg = _ngrams(ref, n)
    hg = _ngrams(hyp, n)
    pairs = sorted((h, rg[g]) for g, h in hg.items() if g in rg)
    chain = _main_run(_lis(pairs))
    if not chain:
        return Alignment([], 0, 0, len(hyp), 0, 0)
    # Expand each anchor into n matched word pairs, keeping strict monotonicity.
    matched: list[tuple[int, int]] = []
    for h, r in chain:
        for k in range(n):
            if not matched or (h + k > matched[-1][0] and r + k > matched[-1][1]):
                matched.append((h + k, r + k))
    ops: list[Op] = []
    coarse = 0
    for (h_a, r_a), (h_b, r_b) in pairwise(matched):
        ops.append(Op(OK, r_a, h_a))
        gr, gh = ref[r_a + 1:r_b], hyp[h_a + 1:h_b]
        if gr or gh:
            if len(gr) * len(gh) > _MAX_GAP_CELLS:
                coarse += 1
            ops.extend(levenshtein_ops(gr, gh, r_a + 1, h_a + 1))
    h_last, r_last = matched[-1]
    ops.append(Op(OK, r_last, h_last))
    return Alignment(
        ops=ops,
        ref_start=matched[0][1],
        ref_end=r_last + 1,
        hyp_head=matched[0][0],
        hyp_tail=len(hyp) - h_last - 1,
        anchors=len(chain),
        coarse_gaps=coarse,
    )


def char_distance(a: str, b: str) -> int:
    """Character Levenshtein distance (used on error runs only, so inputs are short)."""
    if len(a) < len(b):
        a, b = b, a
    prev = list(range(len(b) + 1))
    for i, ca in enumerate(a, 1):
        cur = [i]
        for j, cb in enumerate(b, 1):
            cur.append(min(prev[j - 1] + (ca != cb), prev[j] + 1, cur[j - 1] + 1))
        prev = cur
    return prev[-1]



def _miss_runs(ops: Sequence[Op], count_sub: bool) -> list[tuple[int, int]]:
    """``(start, end)`` of each run of consecutive reference words in ``ops`` that
    are deleted, or with ``count_sub`` deleted or substituted."""
    out: list[tuple[int, int]] = []
    start = end = -1
    for op in ops:
        if op.kind == INS:
            continue
        if op.kind == DEL or (count_sub and op.kind == SUB):
            if start < 0:
                start = op.ref
            end = op.ref + 1
        elif start >= 0:
            out.append((start, end))
            start = -1
    if start >= 0:
        out.append((start, end))
    return out


def dropped_spans(al: Alignment, ref: Sequence[str], hyp: Sequence[str]) -> list[tuple[int, int]]:
    """Every run of reference words the hypothesis is missing, as ``(start, end)``.

    Inside the anchored range a run is consecutive deletions. ``align`` leaves
    reference words before the first anchor and after the last out of
    ``al.ops``; there, the unanchored head (and tail) of both sides are aligned
    word by word, and a run is consecutive reference words with no exact match
    (deleted or substituted). Without an anchor nothing vouches for a
    substitution, so a window that came back as invented text, or a transcript
    that stops early, counts as dropped; matching edge words do not. An edge
    where under half the reference words match exactly is one run as a whole:
    unrelated text still pairs up common words ("the", "and") by chance, and
    those would otherwise split a hallucinated window into short pieces.
    """
    def edge(r0: int, r1: int, h0: int, h1: int) -> list[tuple[int, int]]:
        ops = levenshtein_ops(ref[r0:r1], hyp[h0:h1], r0, h0)
        if 2 * sum(op.kind == OK for op in ops) < r1 - r0:
            return [(r0, r1)] if r1 > r0 else []
        return _miss_runs(ops, count_sub=True)

    if not al.ops:  # no anchor at all: the whole track is unvouched for
        return edge(0, len(ref), 0, len(hyp))
    h_end = len(hyp) - al.hyp_tail
    return (edge(0, al.ref_start, 0, al.hyp_head) + _miss_runs(al.ops, count_sub=False)
            + edge(al.ref_end, len(ref), h_end, len(hyp)))
