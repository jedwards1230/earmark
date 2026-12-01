// Package asrpilot is what decide's audio-vote rung still needs from the
// retired second-ASR pilot (CONTRACT §1.11): the asr_vote vocabulary
// (finding_asr_votes.vote and the rule recorded in detail.rule) and the
// comparison form the votes were normalised with (Normalize). The pilot's
// vote procedure and measurement report were removed with `earmark
// asr-pilot` (migration 23); no new votes are cast. No database, no I/O.
package asrpilot

// VoteRule names the vote procedure the recorded votes were cast under; it is
// in every vote's detail.rule, and the audio-vote rung counts only the votes
// of the rule it is configured with.
const VoteRule = "asr_vote@v2"

// Votes (finding_asr_votes.vote).
const (
	VoteHeardReplacement = "heard_replacement"
	VoteHeardOriginal    = "heard_original"
	VoteNeither          = "neither"
	VoteUnmappable       = "unmappable"
	// VoteStyleOnly is a vote on a style-only correction (case/punctuation
	// only, or a spelling variant such as grey/gray): what was heard is kept
	// in detail.style_vote, but it is never agreement on the word, so it is
	// counted apart from heard_replacement / heard_original.
	VoteStyleOnly = "style_only"
)
