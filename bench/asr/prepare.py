#!/usr/bin/env python3
"""Build the bench work dir: reference texts, name lists, clip audio, manifest.

    python bench/asr/prepare.py --books-mount /mnt/tank-hdd/media/books \
        --work work/ [--set core|full] [--no-audio]

Runs anywhere with ffmpeg and read access to the books share (stdlib only).
Output, all under --work:

    refs/<book>.txt      Gutenberg body (header/licence stripped)
    audio/<clip>.wav     16 kHz mono s16, one per clip (skipped with --no-audio)
    manifest.json        books (ref path, proper-noun list) + clips (db path,
                         audio path, duration, silence cut points)

Copy the work dir to the GPU host and point run.py at manifest.json there.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
import tomllib
import urllib.request
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from textnorm import extract_names, name_forms, strip_gutenberg, tokenize

HERE = Path(__file__).resolve().parent
# gutenberg.org itself goes down for maintenance; the PGLAF mirror serves the same cache.
MIRRORS = ("https://www.gutenberg.org/cache/epub/{id}/pg{id}.txt",
           "https://gutenberg.pglaf.org/cache/epub/{id}/pg{id}.txt")
DB_PREFIX = "/books/"


def fetch_gutenberg(book_id: int, dest: Path) -> str:
    if dest.exists():
        return dest.read_text(encoding="utf-8")
    last = None
    for url in MIRRORS:
        try:
            with urllib.request.urlopen(url.format(id=book_id), timeout=60) as r:
                body = r.read().decode("utf-8-sig")
            if "*** START OF" in body:
                text = strip_gutenberg(body)
                dest.write_text(text, encoding="utf-8")
                return text
            last = f"{url}: no Gutenberg START marker (maintenance page?)"
        except OSError as e:  # urllib errors subclass OSError
            last = f"{url}: {e}"
    raise SystemExit(f"could not fetch Gutenberg #{book_id}: {last}")


def probe_duration(path: Path) -> float:
    out = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", str(path)],
        capture_output=True, text=True, check=True, encoding="utf-8")
    return float(out.stdout.strip())


def silences(path: Path, noise_db: int = -35, min_sec: float = 0.3) -> list[float]:
    """Midpoints of silences (candidate window cuts shared by every model)."""
    res = subprocess.run(
        ["ffmpeg", "-hide_banner", "-nostats", "-i", str(path), "-af",
         f"silencedetect=noise={noise_db}dB:d={min_sec}", "-f", "null", "-"],
        capture_output=True, text=True, encoding="utf-8", errors="replace", check=True)
    starts = [float(x) for x in re.findall(r"silence_start: ([\d.]+)", res.stderr)]
    ends = [float(x) for x in re.findall(r"silence_end: ([\d.]+)", res.stderr)]
    return [round((s + e) / 2, 3) for s, e in zip(starts, ends)]


def cut(src: Path, dst: Path) -> None:
    subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-i", str(src),
                    "-vn", "-ac", "1", "-ar", "16000", "-sample_fmt", "s16", str(dst)], check=True)


def track_no(name: str) -> str | None:
    m = re.search(r" - (\d+) - ", name)
    return m.group(1) if m else None


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--config", type=Path, default=HERE / "clips.toml")
    ap.add_argument("--books-mount", type=Path, required=True,
                    help="local path of the books root (/books in the DB)")
    ap.add_argument("--work", type=Path, required=True)
    ap.add_argument("--set", choices=("core", "full"), default="core")
    ap.add_argument("--books", help="comma list of book keys (default: all)")
    ap.add_argument("--no-audio", action="store_true", help="refs + manifest only (scoring production)")
    ap.add_argument("--min-name-count", type=int, default=3)
    args = ap.parse_args(argv)

    cfg = tomllib.loads(args.config.read_text(encoding="utf-8"))
    keys = args.books.split(",") if args.books else list(cfg["books"])
    (args.work / "refs").mkdir(parents=True, exist_ok=True)
    (args.work / "audio").mkdir(exist_ok=True)

    manifest: dict = {"set": args.set, "books": {}, "clips": []}
    for key in keys:
        b = cfg["books"][key]
        text = fetch_gutenberg(b["gutenberg"], args.work / "refs" / f"{key}.txt")
        tokens = tokenize(text)
        names = extract_names(tokens, args.min_name_count)
        manifest["books"][key] = {
            "gutenberg": b["gutenberg"], "dir": b["dir"], "ref": f"refs/{key}.txt",
            "names": sorted(names, key=lambda n: -names[n]),
            "name_forms": name_forms(tokens, names),
        }
        book_dir = args.books_mount / b["dir"]
        tracks = sorted(p.name for p in book_dir.iterdir() if p.suffix.lower() in (".m4b", ".m4a", ".mp3"))
        if args.set == "core":
            tracks = [t for t in tracks if track_no(t) in set(b["core"])]
            if len(tracks) != len(b["core"]):
                raise SystemExit(f"{key}: core tracks {b['core']} matched {tracks}")
        for t in tracks:
            clip_id = f"{key}-{track_no(t) or t}"
            src = book_dir / t
            clip = {"id": clip_id, "book": key, "file": DB_PREFIX + b["dir"] + "/" + t,
                    "duration": round(probe_duration(src), 3)}
            if not args.no_audio:
                dst = args.work / "audio" / f"{clip_id}.wav"
                if not dst.exists():
                    print(f"cut {clip_id}", file=sys.stderr)
                    cut(src, dst)
                clip["audio"] = f"audio/{clip_id}.wav"
                clip["silences"] = silences(dst)
            manifest["clips"].append(clip)
    (args.work / "manifest.json").write_text(json.dumps(manifest, indent=1), encoding="utf-8")
    hours = sum(c["duration"] for c in manifest["clips"]) / 3600
    print(f"{len(manifest['clips'])} clips, {hours:.1f} h → {args.work / 'manifest.json'}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
