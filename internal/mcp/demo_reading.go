package mcp

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jedwards1230/earmark/internal/db"
)

// This file is the text behind the reader app in demo mode: runs of
// consecutive chunks of two public-domain books, long enough to page through.
// Like demoPassageHits the text is trimmed and the times are made up.

// demoReadingChunk is one chunk of demo text. Chunks of the same book and file
// follow each other in demoReading.
type demoReadingChunk struct {
	book    string // key into demoPassageBooks
	track   int    // 0-based file
	start   float64
	chapter string
	text    string
}

// Frankenstein opens at the start of the book and carries on in its second
// file. Moby-Dick is one file: its opening, then a jump to The Mast-Head.
var demoReading = []demoReadingChunk{
	{book: "frank", track: 0, start: 0, chapter: "Letter 1", text: "To Mrs. Saville, England. St. Petersburgh, December 11th. You will rejoice to hear that no disaster has accompanied the commencement of an enterprise which you have regarded with such evil forebodings. I arrived here yesterday, and my first task is to assure my dear sister of my welfare and increasing confidence in the success of my undertaking."},
	{book: "frank", track: 0, start: 22.3, chapter: "Letter 1", text: "I am already far north of London, and as I walk in the streets of Petersburgh, I feel a cold northern breeze play upon my cheeks, which braces my nerves and fills me with delight. Do you understand this feeling? This breeze, which has travelled from the regions towards which I am advancing, gives me a foretaste of those icy climes."},
	{book: "frank", track: 1, start: 0, chapter: "Letter 2", text: "To Mrs. Saville, England. Archangel, 28th March. How slowly the time passes here, encompassed as I am by frost and snow! Yet a second step is taken towards my enterprise. I have hired a vessel and am occupied in collecting my sailors; those whom I have already engaged appear to be men on whom I can depend and are certainly possessed of dauntless courage."},
	{book: "moby", track: 0, start: 0, chapter: "Loomings", text: "Call me Ishmael. Some years ago, never mind how long precisely, having little or no money in my purse, and nothing particular to interest me on shore, I thought I would sail about a little and see the watery part of the world. It is a way I have of driving off the spleen and regulating the circulation."},
	{book: "moby", track: 0, start: 21100.4, chapter: "The Mast-Head", text: "But if we Southern whale-fishers are not so snugly housed aloft as Captain Sleet and his Greenlandmen were; yet that disadvantage is greatly counter-balanced by the widely contrasting serenity of those seductive seas in which we South fishers mostly float. For one, I used to lounge up the rigging very leisurely, resting in the top to have a chat with Queequeg, or any one else off duty whom I might find there; then ascending a little way further, and throwing a lazy leg over the top-sail yard, take a preliminary view of the watery pastures, and so at last mount to my ultimate destination."},
	{book: "moby", track: 0, start: 21140.4, chapter: "The Mast-Head", text: "Let me make a clean breast of it here, and frankly admit that I kept but sorry guard. With the problem of the universe revolving in me, how could I, being left completely to myself at such a thought-engendering altitude, how could I but lightly hold my obligations to observe all whale-ships’ standing orders, “Keep your weather eye open, and sing out every time.”"},
	{book: "moby", track: 0, start: 21165.0, chapter: "The Mast-Head", text: "And let me in this place movingly admonish you, ye ship-owners of Nantucket! Beware of enlisting in your vigilant fisheries any lad with lean brow and hollow eye; given to unseasonable meditativeness; and who offers to ship with the Phædon instead of Bowditch in his head. Beware of such an one, I say; your whales must be seen before they can be killed; and this sunken-eyed young Platonist will tow you ten wakes round the world, and never make you one pint of sperm the richer. Nor are these monitions at all unneeded. For nowadays, the whale-fishery furnishes an asylum for many romantic, melancholy, and absent-minded young men, disgusted with the carking cares of earth, and seeking sentiment in tar and blubber. Childe Harold not unfrequently perches himself upon the mast-head of some luckless disappointed whale-ship, and in moody phrase ejaculates: “Roll on, thou deep and dark blue ocean, roll! Ten thousand blubber-hunters sweep over thee in vain.”"},
	{book: "moby", track: 0, start: 21225.8, chapter: "The Mast-Head", text: "Very often do the captains of such ships take those absent-minded young philosophers to task, upbraiding them with not feeling sufficient “interest” in the voyage; half-hinting that they are so hopelessly lost to all honorable ambition, as that in their secret souls they would rather not see whales than otherwise. But all in vain; those young Platonists have a notion that their vision is imperfect; they are short-sighted; what use, then, to strain the visual nerve? They have left their opera-glasses at home. “Why, thou monkey,” said a harpooneer to one of these lads, “we’ve been cruising now hard upon three years, and thou hast not raised a whale yet. Whales are scarce as hen’s teeth whenever thou art up here.”"},
	{book: "moby", track: 0, start: 21272.3, chapter: "The Mast-Head", text: "Perhaps they were; or perhaps there might have been shoals of them in the far horizon; but lulled into such an opium-like listlessness of vacant, unconscious reverie is this absent-minded youth by the blending cadence of waves with thoughts, that at last he loses his identity; takes the mystic ocean at his feet for the visible image of that deep, blue, bottomless soul, pervading mankind and nature; and every strange, half-seen, gliding, beautiful thing that eludes him; every dimly-discovered, uprising fin of some undiscernible form, seems to him the embodiment of those elusive thoughts that only people the soul by continually flitting through it. In this enchanted mood, thy spirit ebbs away to whence it came; becomes diffused through time and space; like Cranmer’s sprinkled Pantheistic ashes, forming at last a part of every shore the round globe over."},
	{book: "moby", track: 0, start: 21325.8, chapter: "The Mast-Head", text: "There is no life in thee, now, except that rocking life imparted by a gently rolling ship; by her, borrowed from the sea; by the sea, from the inscrutable tides of God. But while this sleep, this dream is on ye, move your foot or hand an inch; slip your hold at all; and your identity comes back in horror. Over Descartian vortices you hover. And perhaps, at mid-day, in the fairest weather, with one half-throttled shriek you drop through that transparent air into the summer sea, no more to rise for ever. Heed it well, ye Pantheists!"},
	{book: "moby", track: 0, start: 21363.5, chapter: "The Quarter-Deck", text: "(Enter Ahab: Then, all.) It was not a great while after the affair of the pipe, that one morning shortly after breakfast, Ahab, as was his wont, ascended the cabin-gangway to the deck."},
}

func demoReadingID(i int) string { return fmt.Sprintf("00000000-0000-4000-8001-%012d", i+1) }

func demoReadingResult(i int) db.SearchResultWithMetadata {
	c := demoReading[i]
	return db.SearchResultWithMetadata{
		ID: demoReadingID(i), ChunkID: demoReadingID(i), Content: c.text, ChunkIndex: i, ChapterTitle: c.chapter,
		FilePath: demoPassageBooks[c.book].file(c.track),
		StartSec: c.start, EndSec: c.start + float64(len(strings.Fields(c.text)))/2.6,
	}
}

// demoReadingContext returns the chunks of one file around chunkID, nil when
// the chunk isn't in demoReading.
func demoReadingContext(chunkID string, window int) []db.SearchResultWithMetadata {
	for at := range demoReading {
		if demoReadingID(at) != chunkID {
			continue
		}
		var out []db.SearchResultWithMetadata
		for i := max(0, at-window); i < len(demoReading) && i <= at+window; i++ {
			if demoReading[i].book == demoReading[at].book && demoReading[i].track == demoReading[at].track {
				out = append(out, demoReadingResult(i))
			}
		}
		return out
	}
	return nil
}

// EdgeChunkID returns the first or last demo chunk of a file, "" for the many
// demo files without any text. Job ids are "<directory>#<file>".
func (demoDB) EdgeChunkID(_ context.Context, jobID string, last bool) (string, error) {
	dir, n, _ := strings.Cut(jobID, "#")
	track, err := strconv.Atoi(n)
	if err != nil {
		return "", fmt.Errorf("demo job %q: %w", jobID, err)
	}
	id := ""
	for i, c := range demoReading {
		if demoPassageBooks[c.book].dir != dir || c.track != track {
			continue
		}
		if !last {
			return demoReadingID(i), nil
		}
		id = demoReadingID(i)
	}
	return id, nil
}
