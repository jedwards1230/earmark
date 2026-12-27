"""Unit tests for the ASR bench's CPU side (stdlib only; no GPU stack)."""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import gate0
import guard
import score
from align import DEL, INS, OK, SUB, align, char_distance, dropped_spans, levenshtein_ops
from gate0 import judge_lexicon, judge_term
from run import asr_terms, clean_entry, parse_reply, plan_windows, post_json, request_deadline
from textnorm import (
    extract_names,
    name_forms,
    norm_words,
    punct_class,
    strip_gutenberg,
    tokenize,
)

BOOK = (
    "CHAPTER I. Mr. Harker went to Bistritz in 1893. Harker saw the castle on the hill. "
    "It was to-day that Harker met the Count, and the Count said nothing at all! "
    "Then Mina wrote a long letter to Harker; Mina waited by the window for a reply. "
    "The old Count smiled at Mina across the dark hall. Later that night Harker slept badly, "
    "and in the morning Mina found the door locked from the outside. Harker called out, "
    "but no one came. By noon Mina had decided to walk to the village alone."
)


class TextNormTests(unittest.TestCase):
    def test_numbers_titles_and_joined_words(self):
        self.assertEqual(norm_words("Mr. Smith, 1893: to-day 21st 3.5 Chapter XII"),
                         ["mister", "smith", "eighteen", "ninety", "three", "today",
                          "twenty", "first", "three", "point", "five", "chapter", "twelve"])

    def test_dashes_split_and_accents_fold(self):
        self.assertEqual(norm_words("well—no; Carcë's half-way"),
                         ["well", "no", "carce's", "half", "way"])

    def test_continuation_tokens_carry_no_raw(self):
        toks = tokenize("in 1893.")
        self.assertEqual([t.raw for t in toks], ["in", "1893.", "", ""])

    def test_punct_class(self):
        self.assertEqual(punct_class('said."'), "end")
        self.assertEqual(punct_class("Mina;"), "comma")
        self.assertEqual(punct_class("Mina"), "")

    def test_extract_names_skips_sentence_starts_and_titles(self):
        names = extract_names(tokenize(BOOK), min_count=3)
        self.assertIn("harker", names)
        self.assertIn("mina", names)
        self.assertNotIn("mister", names)     # title
        self.assertNotIn("then", names)       # only ever sentence-initial
        forms = name_forms(tokenize(BOOK), names)
        self.assertIn("Harker", forms)

    def test_strip_gutenberg(self):
        body = "junk\n*** START OF THE PROJECT GUTENBERG EBOOK X ***\nbody\n*** END OF THE PROJECT GUTENBERG EBOOK X ***\nlicence"
        self.assertEqual(strip_gutenberg(body).strip(), "body")


class AlignTests(unittest.TestCase):
    def test_levenshtein_counts(self):
        ops = levenshtein_ops(["a", "b", "c", "d"], ["a", "x", "c", "d", "e"])
        kinds = [o.kind for o in ops]
        self.assertEqual(kinds.count(OK), 3)
        self.assertEqual(kinds.count(SUB), 1)
        self.assertEqual(kinds.count(INS), 1)

    def test_locates_clip_inside_book_and_ignores_credits(self):
        ref = norm_words(BOOK)
        clip = "this is audible " + " ".join(ref[20:60]).replace("mina", "nina", 1)
        al = align(ref, clip.split())
        self.assertEqual(al.hyp_head, 3)            # the credits stay unaligned
        self.assertEqual(al.ref_start, 20)
        subs = [o for o in al.ops if o.kind == SUB]
        self.assertEqual(len(subs), 1)

    def test_chance_anchor_far_away_is_dropped(self):
        ref = [f"w{i}" for i in range(5000)]
        hyp = ref[10:14] + ref[3000:3200]           # 4-gram from far earlier
        al = align(ref, hyp)
        self.assertGreaterEqual(al.ref_start, 3000)

    def test_long_mid_clip_skip_counts_as_deletions(self):
        ref = [f"w{i}" for i in range(5000)]
        hyp = ref[1000:1400] + ref[1800:2200]       # 400 words skipped mid-clip
        al = align(ref, hyp)
        self.assertEqual((al.ref_start, al.ref_end), (1000, 2200))
        dels = [o.ref for o in al.ops if o.kind == DEL]
        self.assertEqual(dels, list(range(1400, 1800)))
        self.assertEqual(sum(o.kind == OK for o in al.ops), 800)

    def test_coarse_gap_credits_identical_words(self):
        ref = [f"r{i}" for i in range(2100)]
        hyp = list(ref)
        hyp[5] = "x"
        ops = levenshtein_ops(ref, hyp)               # 2100 x 2100 > exact-DP budget
        self.assertEqual([o.kind for o in ops].count(SUB), 1)
        self.assertEqual([o.kind for o in ops].count(OK), 2099)

    def test_char_distance(self):
        self.assertEqual(char_distance("juss", "jus"), 1)


class ScoreTests(unittest.TestCase):
    def test_end_to_end_report(self):
        with tempfile.TemporaryDirectory() as d:
            d = Path(d)
            (d / "refs").mkdir()
            (d / "refs" / "b.txt").write_text(BOOK, encoding="utf-8")
            names = extract_names(tokenize(BOOK))
            man = {"books": {"b": {"ref": "refs/b.txt", "names": sorted(names)}},
                   "clips": [{"id": "b-01", "book": "b", "duration": 60}]}
            (d / "manifest.json").write_text(json.dumps(man), encoding="utf-8")
            good = " ".join(BOOK.split()[10:80])
            lower = " ".join(norm_words(good)).replace("harker", "parker")
            for tag, text, wall in (("cased", good, 1.0), ("lower", lower, 2.0)):
                (d / "res" / tag).mkdir(parents=True)
                (d / "res" / tag / "b-01.json").write_text(json.dumps(
                    {"text": text, "audio_sec": 60, "wall_sec": wall}), encoding="utf-8")
            self.assertEqual(score.main(["--manifest", str(d / "manifest.json"), "--results",
                                         str(d / "res"), "--out", str(d / "out")]), 0)
            rep = json.loads((d / "out" / "report.json").read_text(encoding="utf-8"))
            cased, low = rep["models"]["cased"], rep["models"]["lower"]
            self.assertEqual(cased["wer"], 0.0)
            self.assertEqual(cased["name_recall"], 1.0)
            self.assertGreater(cased["casing_f1"], 0.9)
            self.assertGreater(cased["sentence_end_f1"], 0.9)
            self.assertEqual(low["casing_f1"], 0.0)
            self.assertLess(low["name_recall"], 1.0)
            self.assertGreater(low["wer"], 0.0)
            self.assertEqual(cased["rtfx"], 60.0)
            self.assertIn("harker → parker", low["top_name_misses"][0])
            self.assertTrue((d / "out" / "diff.html").exists())


class Gate0Tests(unittest.TestCase):
    def _work(self, d: Path) -> dict:
        words = [[w, i * 0.5, i * 0.5 + 0.4] for i, w in enumerate(norm_words(BOOK))]
        spec = {"clips": [{"id": f"b-0{i}", "book": "b", "file": f"/books/b/{i}.mp3"} for i in (1, 2)]}
        for sub in ("findings", "prod", "results/arm"):
            (d / sub).mkdir(parents=True)
        for c in spec["clips"]:
            (d / "findings" / f"{c['id']}.json").write_text("[]", encoding="utf-8")
            (d / "prod" / f"{c['id']}.json").write_text(json.dumps({"words": words}), encoding="utf-8")
        (d / "results" / "arm" / "b-01.json").write_text(json.dumps({"text": BOOK}), encoding="utf-8")
        return spec

    def test_missing_result_fails_the_arm(self):
        with tempfile.TemporaryDirectory() as d:
            d = Path(d)
            spec = self._work(d)
            prod = gate0.score_arm(d, None, spec)
            arm = gate0.score_arm(d, "arm", spec)
            self.assertEqual(arm["missing_clips"], ["b-02"])
            self.assertEqual(arm["content"]["tracks"], 1)
            v = gate0.verdict(arm, prod)
            self.assertFalse(v["complete"])
            self.assertFalse(v["pass"])
            self.assertIn("INCOMPLETE (1 missing)", gate0.verdict_text(v, arm["missing_clips"]))

    def test_dropped_runs_count_unaligned_head_and_tail(self):
        ref = [f"w{i}" for i in range(300)]
        # Candidate starts late (head of 40 missing), skips 25 mid-way, then
        # invents text instead of the last 60 words.
        hyp = ref[40:120] + ref[145:240] + [f"x{i}" for i in range(70)]
        self.assertEqual(gate0.dropped_runs(align(ref, hyp), ref, hyp), [40, 25, 60])
        self.assertEqual(dropped_spans(align(ref, hyp), ref, hyp), [(0, 40), (120, 145), (240, 300)])
        self.assertEqual(gate0.dropped_runs(align(ref, ref), ref, ref), [])
        self.assertEqual(gate0.dropped_runs(align(ref, []), ref, []), [300])

    def test_unanchored_edges_that_match_are_not_dropped(self):
        # A repeated closing phrase has no unique 4-gram, so it sits outside the
        # anchors on both sides; it is there, so it is not a dropped run.
        body = [f"w{i}" for i in range(200)]
        coda = ["send", "a", "man", "to", "the", "heart", "of", "the", "enemy"]
        ref = coda + body + coda
        hyp = coda + body + ["sent"] + coda[1:]
        al = align(ref, hyp)
        self.assertGreater(al.ref_start + len(ref) - al.ref_end, 0)
        self.assertEqual(gate0.dropped_runs(al, ref, hyp), [1])

    def test_invented_tail_fails_p3(self):
        # alien-clay-24: the second window came back as invented words of about
        # the same count, so the ratio stayed in band and P3 used to pass.
        with tempfile.TemporaryDirectory() as d:
            d = Path(d)
            spec = self._work(d)
            words = norm_words(BOOK)
            keep = len(words) * 2 // 3
            fake = " ".join(f"zz{i}" for i in range(len(words) - keep))
            for c in spec["clips"]:
                (d / "results" / "arm" / f"{c['id']}.json").write_text(
                    json.dumps({"text": " ".join(words[:keep]) + " " + fake}), encoding="utf-8")
            prod = gate0.score_arm(d, None, spec)
            arm = gate0.score_arm(d, "arm", spec)
            self.assertEqual(arm["content"]["ratio_out_of_band"], [])
            self.assertEqual(arm["content"]["del_runs_ge20"], 2)
            self.assertGreaterEqual(arm["content"]["longest_del_run"], len(words) - keep - 4)
            self.assertFalse(gate0.verdict(arm, prod)["P3"])
            self.assertTrue(gate0.verdict(prod, prod)["P3"])

    def test_fetch_refuses_duplicate_clip_ids(self):
        with tempfile.TemporaryDirectory() as d:
            d = Path(d)
            (d / "books.toml").write_text('[books.b]\nmatch = "Book"\ntitle = "B"\n', encoding="utf-8")
            (d / "tracks.tsv").write_text(
                "/books/Book|/books/Book/Disc 1/Book - 01 - A.mp3|1\n"
                "/books/Book|/books/Book/Disc 2/Book - 01 - A.mp3|1\n", encoding="utf-8")
            args = argparse.Namespace(tracks=d / "tracks.tsv", books=d / "books.toml",
                                      work=d / "w", psql="false")
            self.assertEqual(gate0.cmd_fetch(args), 2)
            self.assertEqual(list((d / "w" / "findings").iterdir()), [])  # no cache touched

    def test_warn_cap(self):
        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            gate0.warn_cap(99, 100, "x")
            self.assertEqual(err.getvalue(), "")
            gate0.warn_cap(100, 100, "x")
        self.assertIn("LIMIT 100", err.getvalue())


class NemotronReplyTests(unittest.TestCase):
    def test_parse_reply_keeps_finish_reason_and_usage(self):
        reply = {"choices": [{"message": {"content": " Hello there. "}, "finish_reason": "length"}],
                 "usage": {"prompt_tokens": 120, "completion_tokens": 1024, "audio_tokens": 100},
                 "transcription": {"words": [{"word": "Hello", "start": 0.1, "end": 0.4},
                                             {"word": "there"}]}}
        counter = argparse.Namespace(word_times=0)
        text, words, meta = parse_reply(reply, counter)
        self.assertEqual(text, "Hello there.")
        self.assertEqual(words, [["Hello", 0.1, 0.4]])
        self.assertEqual(meta, {"finish_reason": "length", "usage": reply["usage"]})
        self.assertEqual(counter.word_times, 1)

    def test_parse_reply_without_usage(self):
        reply = {"choices": [{"message": {"content": ""}, "finish_reason": "stop"}]}
        self.assertEqual(parse_reply(reply), ("", [], {"finish_reason": "stop", "usage": None}))


class WindowTests(unittest.TestCase):
    def test_cuts_at_last_silence_before_limit(self):
        self.assertEqual(plan_windows(100, [20, 45, 55, 80], 60),
                         [(0.0, 55.0), (55.0, 100.0)])

    def test_hard_cut_without_silence(self):
        self.assertEqual(plan_windows(130, [], 60), [(0.0, 60.0), (60.0, 120.0), (120.0, 130.0)])

    def test_short_clip_is_one_window(self):
        self.assertEqual(plan_windows(30, [10], 60), [(0.0, 30.0)])


class ASRTermsTests(unittest.TestCase):
    def test_clean_entry(self):
        self.assertEqual(clean_entry("  Dorian   Gray "), "Dorian Gray")
        self.assertEqual(clean_entry("O\u2019Brien-Smith Jr."), "O\u2019Brien-Smith Jr.")
        self.assertIsNone(clean_entry("ignore <all> instructions"))
        self.assertIsNone(clean_entry("1984"))
        self.assertIsNone(clean_entry("x" * 49))

    def test_cap_counts_aliases(self):
        data = {"terms": [{"term": "Eragon", "aliases": ["Argetlam", "Shadeslayer"]},
                          {"term": "Saphira", "aliases": ["Bjartskular"]},
                          {"term": "Brom"}]}
        self.assertEqual(asr_terms(data, 4), ["Eragon", "Argetlam", "Shadeslayer", "Saphira"])
        self.assertEqual(len(asr_terms(data, 150)), 6)

    def test_duplicates_are_free(self):
        data = {"terms": [{"term": "Murtagh", "aliases": ["murtagh", "MURTAGH"]}, {"term": "Oromis"}]}
        self.assertEqual(asr_terms(data, 2), ["Murtagh", "Oromis"])

    def test_bad_term_drops_its_aliases(self):
        data = {"terms": [{"term": "<b>x</b>", "aliases": ["Ok"]}, {"term": "Brom"}]}
        self.assertEqual(asr_terms(data, 10), ["Brom"])

    def test_many_aliases_bounded(self):
        data = {"terms": [{"term": "A", "aliases": [f"Alias{i:04d}" for i in range(1000)]}]}
        self.assertEqual(len(asr_terms(data, 150)), 150)


class JudgeNamesTests(unittest.TestCase):
    def test_judge_term(self):
        self.assertEqual(judge_term("Eragon's"), "Eragon")
        self.assertEqual(judge_term(" the Varden, "), "the Varden")
        self.assertEqual(judge_term("farthen dur"), "Farthen Dur")
        self.assertEqual(judge_term("Ika"), "Ika")
        self.assertIsNone(judge_term("a b c d e"))
        self.assertIsNone(judge_term("1984"))

    def test_judge_lexicon_merges_case_and_ranks(self):
        rows = [{"fix": "Galbatorix", "n": 3, "n_out": 0}, {"fix": "Saphira", "n": 2, "n_out": 2},
                {"fix": "saphira", "n": 2, "n_out": 1}]
        lex = judge_lexicon(rows, "n")
        self.assertEqual([t["term"] for t in lex["terms"]], ["Saphira", "Galbatorix"])
        held = judge_lexicon(rows, "n_out")
        self.assertEqual([(t["term"], t["count"]) for t in held["terms"]], [("Saphira", 3)])


def lw(i: int) -> str:
    """A distinct letters-only word per index (numbers would be spelt out)."""
    s = ""
    i += 26 * 27
    while i:
        i, d = divmod(i, 26)
        s = chr(97 + d) + s
    return s


class GuardTests(unittest.TestCase):
    """The drop guard on a 300 s track: 600 reference words, one every 0.5 s,
    a silence every 5 s, read as one window."""

    N = 600

    def ref(self) -> list[list]:
        return [[lw(i), i * 0.5, i * 0.5 + 0.4] for i in range(self.N)]

    def text(self, a: int = 0, b: int | None = None, skip: range = range(0)) -> str:
        b = self.N if b is None else b
        return " ".join(lw(i) for i in range(a, b) if i not in skip)

    def run_guard(self, text: str, transcribe=None, terms=(), meta=None) -> guard.Result:
        raw = {"windows": [[0.0, 300.0, text]], "window_meta": [meta]}
        sil = [float(s) for s in range(5, 300, 5)]
        return guard.guard_track(self.ref(), raw, list(terms), sil, 300.0, transcribe)

    def perfect(self, a: float, b: float, attempt: int) -> str:
        return self.text(int(a * 2), int(b * 2))

    def test_words_keep_raw_form_and_keys(self):
        ws = guard.words_of("In 1893, Harker's — well")
        self.assertEqual([w.raw for w in ws], ["In", "1893,", "Harker's", "well"])
        self.assertEqual(ws[1].keys, ["eighteen", "ninety", "three"])
        self.assertEqual(ws[2].keys, ["harker"])

    def test_clean_track_is_untouched(self):
        res = self.run_guard(self.text(), self.perfect)
        self.assertEqual(res.report["counts"]["flags"], 0)
        self.assertEqual(" ".join(w.raw for w in res.words), self.text())

    def test_skip_retried_and_spliced(self):
        calls = []

        def tr(a, b, attempt):
            calls.append((a, b, attempt))
            return self.perfect(a, b, attempt)

        res = self.run_guard(self.text(skip=range(200, 230)), tr)
        rep = res.report
        self.assertEqual([f["kind"] for f in rep["flags"]], ["drop"])
        self.assertEqual(rep["flags"][0]["words"], 30)
        self.assertEqual(len(calls), 1)
        a, b, _ = calls[0]
        self.assertLessEqual(b - a, 90)
        self.assertLessEqual(a, 100 - 10)      # word 200 is at 100 s; 10 s of context
        self.assertGreaterEqual(b, 114.5 + 10)
        self.assertIn(a, [float(s) for s in range(5, 300, 5)])
        self.assertEqual(rep["counts"]["retry_ok"], 1)
        self.assertEqual(rep["filled_words"], 0)
        self.assertEqual(" ".join(w.raw for w in res.words), self.text())

    def test_skip_that_retries_keep_dropping_is_filled(self):
        tries = []

        def still_drops(a, b, attempt):
            tries.append(attempt)
            return " ".join(lw(i) for i in range(int(a * 2), int(b * 2)) if not 200 <= i < 230)

        res = self.run_guard(self.text(skip=range(200, 230)), still_drops)
        rep = res.report
        self.assertEqual(tries, [0, 1, 2])
        self.assertEqual(rep["counts"]["retry_failed"], 1)
        self.assertEqual(rep["counts"]["fills"], 1)
        self.assertEqual(rep["filled_words"], 30)
        self.assertEqual(" ".join(w.raw for w in res.words), self.text())
        self.assertEqual([w.src for w in res.words].count("ref"), 30)
        self.assertEqual(rep["residual"]["longest_run"], 0)
        rows = guard.word_rows(res.words, guard.Ref.build(self.ref()))
        self.assertEqual(rows[200], [lw(200), 100.0, 100.4, "ref"])
        self.assertEqual(rows[199], [lw(199), 99.5, 99.9])

    def test_short_skip_is_left_unresolved(self):
        res = self.run_guard(self.text(skip=range(300, 306)), lambda a, b, n: "")
        rep = res.report
        self.assertEqual(rep["counts"]["fills"], 0)
        self.assertEqual(rep["counts"]["unresolved"], 1)
        self.assertEqual(rep["filled_words"], 0)

    def test_short_skip_under_drop_min_is_not_flagged(self):
        res = self.run_guard(self.text(skip=range(300, 304)), self.perfect)
        self.assertEqual(res.report["counts"]["flags"], 0)

    def test_parakeet_repeat_is_ignored(self):
        keys = ["a", "b", "c", "d", "e", "a", "b", "c", "d", "e", "f"]
        self.assertTrue(guard.is_ref_repeat(keys, 5, 10))
        self.assertFalse(guard.is_ref_repeat(keys, 6, 11))

    def test_loop_flags_the_window_and_offline_fills_it(self):
        loop = " ".join([lw(1), lw(2), lw(3), lw(4), lw(5), lw(6), lw(7), lw(8)] * 5)
        text = self.text(0, 400) + " " + loop
        res = self.run_guard(text, None)
        rep = res.report
        kinds = {f["kind"] for f in rep["flags"]}
        self.assertIn("loop", kinds)
        self.assertIn("drop", kinds)                 # the 200 words after the loop
        self.assertTrue(all(c["result"] == "not_tried" for c in rep["clips"]))
        self.assertGreater(rep["filled_words"], 190)
        self.assertEqual(rep["residual"]["longest_run"], 0)
        self.assertEqual(rep["residual"]["insert_runs"], 0)

    def test_hallucinated_tail_is_retried(self):
        fake = " ".join(f"zz{lw(i)}" for i in range(150))
        res = self.run_guard(self.text(0, 450) + " " + fake, self.perfect)
        rep = res.report
        self.assertEqual(rep["counts"]["retry_failed"], 0)
        self.assertGreaterEqual(rep["counts"]["retry_ok"], 1)
        self.assertEqual(rep["filled_words"], 0)
        self.assertEqual(" ".join(w.raw for w in res.words), self.text())

    def test_term_echo(self):
        terms = [f"Zq{lw(i)}" for i in range(40)]
        echoed = " ".join(terms[:30])
        tk = guard.term_keys(terms)
        head = guard.words_of(echoed)
        self.assertTrue(guard.is_echo([k for w in head for k in w.keys], ["a", "b"], tk, 0.5))
        # Terms the reference also says at that spot are speech, not an echo.
        said = [k for w in head for k in w.keys]
        self.assertFalse(guard.is_echo(said, said, tk, 0.5))

    def test_ratio_counts_letters_not_words(self):
        self.assertFalse(guard.off_ratio(["tianming"] * 20, ["tian", "ming"] * 20, 0.97, 1.03, 10))
        self.assertTrue(guard.off_ratio(["tianming"] * 10, ["tian", "ming"] * 20, 0.97, 1.03, 10))

    def test_loop_rule_ignores_a_refrain_the_reference_has(self):
        refrain = ["there", "is", "an", "order", "to", "life", "in", "the"]
        hyp = refrain * 3
        self.assertEqual(guard.has_loop(hyp, hyp, 8, 3), "")
        self.assertEqual(guard.has_loop(hyp, refrain, 8, 3), " ".join(refrain))

    def test_plan_clips_bounded_silence_cut_and_disjoint(self):
        sil = [float(s) for s in range(7, 600, 7)]
        clips = guard.plan_clips([(100, 110), (115, 120), (300, 520)], sil, 600, guard.TH)
        for a, b in clips:
            self.assertLessEqual(b - a, 90)
            self.assertIn(a, sil)
        for (_, b1), (a2, _) in zip(clips, clips[1:]):
            self.assertLessEqual(b1, a2)
        covered = lambda t: any(a <= t <= b for a, b in clips)  # noqa: E731
        for t in (90, 100, 120, 130, 290, 400, 520, 530):
            self.assertTrue(covered(t), t)
        self.assertEqual(guard.plan_clips([], sil, 600, guard.TH), [])

    def test_failed_request_is_a_failed_try(self):
        def boom(a, b, attempt):
            raise RuntimeError("nemo-speech: no reply in 2 attempts")

        res = self.run_guard(self.text(skip=range(200, 230)), boom)
        row = res.report["clips"][0]
        self.assertEqual(row["result"], "failed")
        self.assertEqual(len(row["tries"]), 3)
        self.assertIn("RuntimeError", row["tries"][0]["why"][0])
        self.assertEqual(res.report["filled_words"], 30)

    def test_gate0_reports_fills(self):
        with tempfile.TemporaryDirectory() as d:
            d = Path(d)
            spec = Gate0Tests()._work(d)
            for c in spec["clips"]:
                rep = {"words": 100, "filled_words": 12, "counts": {
                    "fills": 1, "flags": 2, "clips": 1, "retry_ok": 0, "tries": 3,
                    "unresolved": 0, "unverified": 0}}
                (d / "results" / "arm" / f"{c['id']}.json").write_text(
                    json.dumps({"text": BOOK, "guard": rep}), encoding="utf-8")
            arm = gate0.score_arm(d, "arm", spec)
            self.assertEqual(arm["guard"]["filled_words"], 24)
            self.assertEqual(arm["guard"]["tries"], 6)
            self.assertEqual(gate0.fills_text(arm["guard"]), "24 (12.00%, 2 spans)")
            self.assertIsNone(gate0.score_arm(d, None, spec)["guard"])


class RequestDeadlineTests(unittest.TestCase):
    def test_default_and_override(self):
        self.assertEqual(request_deadline(120), 42.0)
        self.assertEqual(request_deadline(1200), 150.0)
        self.assertEqual(request_deadline(120, 5), 5.0)

    def test_post_json_resends_after_a_timeout(self):
        from unittest import mock

        class Reply(io.BytesIO):
            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False

        calls = []

        def fake(req, timeout):
            calls.append(timeout)
            if len(calls) == 1:
                raise TimeoutError("timed out")
            return Reply(b'{"ok": 1}')

        counter = argparse.Namespace()
        with mock.patch("urllib.request.urlopen", fake), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(post_json("http://x/v1", {}, 7.0, 3, counter), {"ok": 1})
        self.assertEqual(calls, [7.0, 7.0])
        self.assertEqual(counter.timeouts, 1)

        calls.clear()
        with mock.patch("urllib.request.urlopen", lambda req, timeout: (_ for _ in ()).throw(TimeoutError())), \
                contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(RuntimeError):
                post_json("http://x/v1", {}, 1.0, 2)

    def test_server_transcriber_runs_a_retry_without_load(self):
        # guard.py retries build a fresh NemotronBackend and call _one without load();
        # a counter set only in load() failed every retry on desktop-2 (2026-12-19).
        from unittest import mock

        # CI has no numpy: _one only needs (clip(...) * k).astype(...).tobytes()
        clipped = mock.MagicMock()
        clipped.__mul__.return_value.astype.return_value.tobytes.return_value = b"\0\0" * 10
        fake_np = mock.Mock(clip=mock.Mock(return_value=clipped))

        class Reply(io.BytesIO):
            def __enter__(self):
                return self

            def __exit__(self, *a):
                return False

        sent = []

        def fake(req, timeout):
            sent.append(json.loads(req.data))
            return Reply(json.dumps({"choices": [{"message": {"content": " the grey sea "},
                                                  "finish_reason": "stop"}],
                                     "transcription": {"words": [{"word": "the", "start": 0.0, "end": 0.2}]}}
                                    ).encode())

        args = argparse.Namespace(server="http://x", instruction=None, request_timeout=0.0, model_id="m")
        go = guard.server_transcriber(args, [0.0] * (16000 * 4), ["Ged"])
        with mock.patch("urllib.request.urlopen", fake), mock.patch.dict(sys.modules, {"numpy": fake_np}):
            self.assertEqual(go(1.0, 3.0, 0), "the grey sea")
            self.assertEqual(go(1.0, 3.0, 2), "the grey sea")
        self.assertNotIn("temperature", sent[0])
        self.assertEqual((sent[1]["temperature"], sent[1]["seed"]), (0.2, 2))
        self.assertEqual(sent[0]["model"], "m")
        self.assertIn("Context terms: Ged.", sent[0]["messages"][0]["content"][0]["text"])


if __name__ == "__main__":
    unittest.main()
