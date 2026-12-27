package mcp

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/patch"
)

// This file is the correction queue of the "fixes" demo scenarios, for the
// fixes app: public-domain sentences with a word a speech model could mishear.
// The mishearings, files, times and scores are made up.

// demoFix is one proposed correction: heard, in its sentence, should be right.
type demoFix struct {
	file                 string
	start                float64
	before, heard, after string
	right                string
	issue                string
	confidence           float64
}

var demoFixes = []demoFix{
	{
		file: "/books/audio-libation/Herman Melville/Moby-Dick [B000000001]/012 - Biographical.mp3", start: 21,
		heard: "Quick wag", right: "Queequeg", issue: "misheard_proper_noun", confidence: 0.98,
		after: " was a native of Rokovoko, an island far away to the West and South. It is not down in any map; true places never are.",
	},
	{
		file: "/books/audio-libation/Herman Melville/Moby-Dick [B000000001]/023 - The Lee Shore.mp3", start: 34,
		before: "Some chapters back, one Bulkington was spoken of, a tall, newlanded mariner, encountered in New Bedford at the inn. When on that shivering winter’s night, the ",
		heard:  "peak wad", right: "Pequod", issue: "misheard_proper_noun", confidence: 0.94,
		after: " thrust her vindictive bows into the cold malicious waves, who should I see standing at her helm but Bulkington! I looked with sympathetic awe and fearfulness upon the man, who in mid-winter just landed from a four years’ dangerous voyage, could so unrestingly push off again for still another tempestuous term.",
	},
	{
		file: "/books/audio-libation/Herman Melville/Moby-Dick [B000000001]/001 - Loomings.mp3", start: 52,
		before: "whenever it is a damp, drizzly November in my soul; whenever I find myself involuntarily pausing before coffin warehouses, and bringing up the rear of every funeral I meet; and especially whenever my ",
		heard:  "hypos", right: "hippos", issue: "misheard_word", confidence: 0.61,
		after: " get such an upper hand of me, that it requires a strong moral principle to prevent me from deliberately stepping into the street, and methodically knocking people’s hats off, then, I account it high time to get to sea as soon as I can.",
	},
	{
		file: "/books/audio-libation/Mary Shelley/Frankenstein [B000000004]/Frankenstein - 07.mp3", start: 12,
		before: "When I had attained the age of seventeen my parents resolved that I should become a student at the university of ",
		heard:  "Ingle Stat", right: "Ingolstadt", issue: "misheard_proper_noun", confidence: 0.97,
		after: ". I had hitherto attended the schools of Geneva, but my father thought it necessary for the completion of my education that I should be made acquainted with other customs than those of my native country.",
	},
	{
		file: "/books/audio-libation/Jane Austen/Pride and Prejudice [B000000006]/Pride and Prejudice [B000000006].m4b", start: 74,
		before: "“My dear Mr. Bennet,” said his lady to him one day, “have you heard that ",
		heard:  "never field", right: "Netherfield", issue: "misheard_proper_noun", confidence: 0.93,
		after: " Park is let at last?” Mr. Bennet replied that he had not. “But it is,” returned she; “for Mrs. Long has just been here, and she told me all about it.” Mr. Bennet made no answer.",
	},
	{
		file: "/books/audio-libation/Bram Stoker/Dracula [B000000005]/Dracula - 01.mp3", start: 1712,
		before: "Then the mountains seemed to come nearer to us on each side and to frown down upon us; we were entering on the ",
		heard:  "Borneo", right: "Borgo", issue: "misheard_proper_noun", confidence: 0.88,
		after: " Pass. One by one several of the passengers offered me gifts, which they pressed upon me with an earnestness which would take no denial.",
	},
	{
		file: "/books/audio-libation/Jules Verne/Twenty Thousand Leagues Under the Sea [B000000003]/Twenty Thousand Leagues Under the Sea [B000000003].m4b", start: 2811,
		before: "Thus the Abraham Lincoln wanted for no means of destruction; and, what was better still, she had on board ",
		heard:  "netherland", right: "Ned Land", issue: "misheard_proper_noun", confidence: 0.9,
		after: ", the prince of harpooners. Ned Land was a Canadian, with an uncommon quickness of hand, and who knew no equal in his dangerous occupation.",
	},
	{
		// "more" is in the passage twice and nothing says which is meant, so
		// this one can't be placed.
		file: "/books/audio-libation/Arthur Conan Doyle/The Hound of the Baskervilles [B000000007]/08 - First Report of Dr. Watson.mp3", start: 25,
		before: "My previous letters and telegrams have kept you pretty well up to date as to all that has occurred in this most God-forsaken corner of the world. The longer one stays here the more does the spirit of the ",
		heard:  "more", right: "moor", issue: "homophone", confidence: 0.82,
		after: " sink into one’s soul, its vastness, and also its grim charm.",
	},
}

// chunk is the fixture chunk the correction anchors into, one per correction.
func (f demoFix) chunk() demoChunk {
	n := 0
	for i := range demoFixes {
		if demoFixes[i].file == f.file {
			n = i + 1
		}
	}
	return demoChunk{
		id:           fmt.Sprintf("33333333-3333-4333-8333-%012d", n),
		transcriptID: fmt.Sprintf("bbbbbbbb-3333-4333-8333-%012d", n),
		filePath:     f.file, chunkIndex: 0,
		startSec: f.start, endSec: f.start + 30,
		text: f.before + f.heard + f.after,
	}
}

// seedDemoFixes builds the queue. Every row is still to be decided.
func seedDemoFixes() []db.CorrectionDetail {
	now := time.Now().UTC()
	rows := make([]db.CorrectionDetail, 0, len(demoFixes))
	for i, f := range demoFixes {
		c := f.chunk()
		hash, index := patch.ChunkHash(c.text), c.chunkIndex
		row := db.CorrectionDetail{
			ID: fmt.Sprintf("f1000000-0000-4000-8000-%012d", i+1), TranscriptID: c.transcriptID,
			FilePath: f.file, BookDir: filepath.Dir(f.file), ChunkID: &c.id, ChunkIndex: &index,
			StartSec: f.start, EndSec: f.start + 8, OriginalText: f.heard, SuggestedCorrection: &f.right,
			IssueType: f.issue, Confidence: f.confidence, Model: "qwen2.5-14b-instruct", Origin: db.OriginJudge,
			PatchState: patch.StateProposed, CreatedAt: now.Add(-time.Duration(i) * time.Minute),
			ChunkTextSHA256: &hash, ChunkText: c.text,
		}
		if strings.Count(c.text, f.heard) == 1 {
			offset, occurrence := len([]rune(f.before)), 0
			row.AnchorOffset, row.AnchorOccurrence = &offset, &occurrence
		}
		rows = append(rows, row)
	}
	// The order the real query lists them in.
	slices.SortStableFunc(rows, func(a, b db.CorrectionDetail) int { return cmp.Compare(b.Confidence, a.Confidence) })
	return rows
}
