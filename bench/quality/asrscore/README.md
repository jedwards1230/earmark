# asrscore (vendored)

`textnorm.py`, `align.py` and `score.py` are byte-for-byte copies of
`bench/asr/` from jedwards1230/earmark#240 (the ASR bench), so the quality
bench scores final text with exactly the scorer the ASR bench reports raw
ASR with: same normalisation, alignment and metrics.

TODO(jedwards1230/earmark#240): once that PR merges, delete this directory
and point `run.py` at `bench/asr/` instead. `test_quality.py` checks the
copies still match `bench/asr/` whenever that directory exists.
