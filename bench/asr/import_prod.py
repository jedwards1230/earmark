#!/usr/bin/env python3
"""Export production transcripts for the manifest's clips as a bench result.

    python bench/asr/import_prod.py --manifest work/manifest.json --out work/results/prod \
        --psql "psql $DATABASE_URL"
    # or, from a workstation with cluster access:
    #   --psql "kubectl -n earmark exec -i earmark-pg-1 -c postgres -- psql -U postgres -d earmark"

Reads ONE transcript row per query (``LIMIT 1``) — never a bulk read of the
segments column, which once OOM-killed earmark-pg. The file path is passed as a
psql variable (``:'fp'``), so it is quoted by psql, not by this script.
"""

from __future__ import annotations

import argparse
import json
import shlex
import subprocess
from pathlib import Path

QUERY = ("SELECT json_build_object('model', model_name, 'segments', segments)::text "
         "FROM transcripts WHERE file_path = :'fp' LIMIT 1;\n")


def clip_text(segments: list[dict]) -> str:
    words = []
    for seg in segments:
        ws = seg.get("words") or []
        if ws:
            words.extend(w["word"] for w in ws)
        elif seg.get("text"):
            words.append(seg["text"])
    return " ".join(words)


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifest", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--psql", required=True, help="psql command line (reads SQL on stdin)")
    args = ap.parse_args(argv)

    man = json.loads(args.manifest.read_text(encoding="utf-8"))
    args.out.mkdir(parents=True, exist_ok=True)
    model = None
    for clip in man["clips"]:
        dst = args.out / f"{clip['id']}.json"
        if dst.exists():
            continue
        cmd = shlex.split(args.psql) + ["-At", "-v", "ON_ERROR_STOP=1", "-v", f"fp={clip['file']}"]
        res = subprocess.run(cmd, input=QUERY, capture_output=True, text=True, check=True)
        if not res.stdout.strip():
            print(f"warn: no production transcript for {clip['file']}")
            continue
        row = json.loads(res.stdout)
        model = row["model"]
        dst.write_text(json.dumps({
            "clip": clip["id"], "text": clip_text(row["segments"]),
            "audio_sec": clip["duration"], "wall_sec": None,
        }), encoding="utf-8")
    (args.out / "run.json").write_text(json.dumps({
        "model": model, "backend": "production", "params": {"source": "transcripts table"},
    }, indent=1), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
