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
import score
from align import DEL, INS, OK, SUB, align, char_distance, levenshtein_ops
from gate0 import judge_lexicon, judge_term
from run import asr_terms, clean_entry, parse_reply, plan_windows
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


if __name__ == "__main__":
    unittest.main()
