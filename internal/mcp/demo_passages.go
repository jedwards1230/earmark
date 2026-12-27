package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/db"
)

// This file is the demo library behind the search tools and the passages app:
// a few public-domain books (text from Project Gutenberg editions, trimmed and
// joined for the demo). The recordings, lengths, ids and scores are made up.

// demoPassageBook is one book of the demo library.
type demoPassageBook struct {
	dir    string
	tracks int     // audio files
	secs   float64 // length of each file
	// untimed is the 0-based file that isn't transcribed yet, -1 for none. Its
	// length is unknown, so the book has no known total.
	untimed int
}

// demoPassageHit is one passage with the text on either side of it.
type demoPassageHit struct {
	book                string // key into demoPassageBooks
	track               int    // 0-based file
	start, end          float64
	chapter             string
	similarity          float64
	before, text, after string
}

// The directories carry made-up catalogue ids, as a real library's do, so the
// demo shows them being cleaned from the titles. Frankenstein is one file per
// chapter; Dracula is still being transcribed.
var demoPassageBooks = map[string]demoPassageBook{
	"moby":   {dir: "/books/audio-libation/Herman Melville/Moby-Dick [B000000001]", tracks: 1, secs: 80640, untimed: -1},
	"crusoe": {dir: "/books/audio-libation/Daniel Defoe/Robinson Crusoe [B000000002]", tracks: 1, secs: 46440, untimed: -1},
	"sea":    {dir: "/books/audio-libation/Jules Verne/Twenty Thousand Leagues Under the Sea [B000000003]", tracks: 1, secs: 38880, untimed: -1},
	"frank":  {dir: "/books/audio-libation/Mary Shelley/Frankenstein [B000000004]", tracks: 28, secs: 1041, untimed: -1},
	"drac":   {dir: "/books/audio-libation/Bram Stoker/Dracula [B000000005]", tracks: 27, secs: 2307, untimed: 3},
}

// demoPassageHits is ordered best match first.
var demoPassageHits = []demoPassageHit{
	{book: "moby", track: 0, start: 54600.0, end: 54618.8, chapter: "The Castaway", similarity: 0.731,
		before: "",
		text:   "Now, in calm weather, to swim in the open ocean is as easy to the practised swimmer as to ride in a spring-carriage ashore. But the awful lonesomeness is intolerable. The intense concentration of self in the middle of such a heartless immensity, my God! who can tell it?",
		after:  "Mark, how when sailors in a dead calm bathe in the open sea, mark how closely they hug their ship and only coast along her sides."},
	{book: "crusoe", track: 0, start: 8901.0, end: 8939.1, chapter: "First Weeks on the Island", similarity: 0.719,
		before: "heirs, as to deliver my thoughts from daily poring over them, and afflicting my mind; and as my reason began now to master my despondency, I began to comfort myself as well as I could, and to set the good against the evil, that I might have something to distinguish my case from worse; and I stated very impartially, like debtor and creditor, the comforts I enjoyed against the miseries I suffered, thus: Evil. Good.",
		text:   "I am cast upon a horrible, desolate island, void of all hope of recovery. But I am alive; and not drowned, as all my ship’s company were. I am singled out and separated, as it were, from all the world, to be miserable. But I am singled out, too, from all the ship’s crew, to be spared from death; and He that miraculously saved me from death can deliver me from this condition. I am divided from mankind, a solitaire; one banished from human society. But I am not starved, and perishing on a barren place, affording no sustenance.",
		after:  "I have no clothes to cover me. But I am in a hot climate, where, if I had clothes, I could hardly wear them. I am without any defence, or means to resist any violence of man or beast. But I am cast on an island where I see no wild beasts to hurt me, as I saw on the coast of Africa; and what if I had been shipwrecked there? I have no soul"},
	{book: "moby", track: 0, start: 20374.1, end: 20412.2, chapter: "The Mast-Head", similarity: 0.712,
		before: "ready-manned boats nigh the beach. But this custom has now become obsolete; turn we then to the one proper mast-head, that of a whale-ship at sea. The three mast-heads are kept manned from sun-rise to sun-set; the seamen taking their regular turns (as at the helm), and relieving each other every two hours. In the serene weather of the tropics it is exceedingly pleasant the mast-head; nay, to a dreamy meditative man it is delightful.",
		text:   "There you stand, a hundred feet above the silent decks, striding along the deep, as if the masts were gigantic stilts, while beneath you and between your legs, as it were, swim the hugest monsters of the sea, even as ships once sailed between the boots of the famous Colossus at old Rhodes. There you stand, lost in the infinite series of the sea, with nothing ruffled but the waves. The tranced ship indolently rolls; the drowsy trade winds blow; everything resolves you into languor. For the most part, in this tropic whaling life, a sublime uneventfulness invests you",
		after:  "you hear no news; read no gazettes; extras with startling accounts of commonplaces never delude you into unnecessary excitements; you hear of no domestic afflictions; bankrupt securities; fall of stocks; are never troubled with the thought of what you shall have for dinner, for all your meals for three years and more are snugly stowed in casks, and your bill of fare is immutable. In one of those southern whalesmen, on a long three"},
	{book: "sea", track: 0, start: 8176.9, end: 8248.8, chapter: "The Man of the Seas", similarity: 0.705,
		before: "be unrivalled in the world; here is a cream, of which the milk has been furnished by the cetacea, and the sugar by the great fucus of the North Sea; and lastly, permit me to offer you some preserve of anemones, which is equal to that of the most delicious fruits.” I tasted, more from curiosity than as a connoisseur, whilst Captain Nemo enchanted me with his extraordinary stories. “You like the sea, Captain?” “",
		text:   "Yes; I love it! The sea is everything. It covers seven-tenths of the terrestrial globe. Its breath is pure and healthy. It is an immense desert, where man is never lonely, for he feels life stirring on all sides. The sea is only the embodiment of a supernatural and wonderful existence. It is nothing but love and emotion; it is the ‘Living Infinite,’ as one of your poets has said. In fact, Professor, Nature manifests herself in it by her three kingdoms, mineral, vegetable, and animal. The sea is the vast reservoir of Nature. The globe began with sea, so to speak; and who knows if it will not end with it? In it is supreme tranquillity. The sea does not belong to despots. Upon its surface men can still exercise unjust laws, fight, tear one another to pieces, and be carried away with terrestrial horrors. But at thirty feet below its level, their reign ceases, their influence is quenched, and their power disappears. Ah! sir, live, live in the bosom of the waters! There only is independence! There I recognise no masters! There I am free!",
		after:  "Captain Nemo suddenly became silent in the midst of this enthusiasm, by which he was quite carried away. For a few moments he paced up and down, much agitated. Then he became more calm, regained his accustomed coldness of expression, and turning towards me, “Now, Professor,” said he, “if you wish to go over the Nautilus, I am at your service.” Captain Nemo rose. I followed him. A double door, contrived at the back"},
	{book: "frank", track: 1, start: 173.5, end: 233.1, chapter: "Letter 2", similarity: 0.694,
		before: "Archangel, 28th March, 17, . How slowly the time passes here, encompassed as I am by frost and snow! Yet a second step is taken towards my enterprise. I have hired a vessel and am occupied in collecting my sailors; those whom I have already engaged appear to be men on whom I can depend and are certainly possessed of dauntless courage.",
		text:   "But I have one want which I have never yet been able to satisfy, and the absence of the object of which I now feel as a most severe evil, I have no friend, Margaret: when I am glowing with the enthusiasm of success, there will be none to participate my joy; if I am assailed by disappointment, no one will endeavour to sustain me in dejection. I shall commit my thoughts to paper, it is true; but that is a poor medium for the communication of feeling. I desire the company of a man who could sympathise with me, whose eyes would reply to mine. You may deem me romantic, my dear sister, but I bitterly feel the want of a friend. I have no one near me, gentle yet courageous, possessed of a cultivated as well as of a capacious mind, whose tastes are like my own, to approve or amend my plans.",
		after:  "How would such a friend repair the faults of your poor brother! I am too ardent in execution and too impatient of difficulties. But it is a still greater evil to me that I am self-educated: for the first fourteen years of my life I ran wild on a common and read nothing but our Uncle Thomas’ books of voyages. At that age I became acquainted with the celebrated poets of our own country; but"},
	{book: "moby", track: 0, start: 77971.8, end: 78008.0, chapter: "The Symphony", similarity: 0.688,
		before: "the measureless sobbing that stole out of the centre of the serenity around. Careful not to touch him, or be noticed by him, he yet drew near to him, and stood there. Ahab turned. “Starbuck!” “Sir.” “Oh, Starbuck! it is a mild, mild wind, and a mild looking sky. On such a day, very much such a sweetness as this, I struck my first whale, a boy-harpooneer of eighteen! Forty, forty, forty years ago! ago!",
		text:   "Forty years of continual whaling! forty years of privation, and peril, and storm-time! forty years on the pitiless sea! for forty years has Ahab forsaken the peaceful land, for forty years to make war on the horrors of the deep! Aye and yes, Starbuck, out of those forty years I have not spent three ashore. When I think of this life I have led; the desolation of solitude it has been; the masoned, walled-town of a Captain’s exclusiveness, which admits but small entrance to any sympathy from the green country without, oh, weariness! heaviness!",
		after:  "Guinea-coast slavery of solitary command! when I think of all this; only half-suspected, not so keenly known to me before, and how for forty years I have fed upon dry salted fare, fit emblem of the dry nourishment of my soul! when the poorest landsman has had fresh fruit to his daily hand, and broken the world’s fresh bread to my mouldy crusts, away, whole oceans away, from that young girl-wife I wedded past fifty,"},
	{book: "drac", track: 6, start: 744.2, end: 795.4, chapter: "Chapter 7", similarity: 0.671,
		before: "seas still terrific, but feel them less, as ship is steadier. 29 July. Another tragedy. Had single watch to-night, as crew too tired to double. When morning watch came on deck could find no one except steersman. Raised outcry, and all came on deck. Thorough search, but no one found. Are now without second mate, and crew in a panic. Mate and I agreed to go armed henceforth and wait for any sign of cause.",
		text:   "30 July. Last night. Rejoiced we are nearing England. Weather fine, all sails set. Retired worn out; slept soundly; awaked by mate telling me that both man of watch and steersman missing. Only self and mate and two hands left to work ship. 1 August. Two days of fog, and not a sail sighted. Had hoped when in the English Channel to be able to signal for help or get in somewhere. Not having power to work sails, have to run before wind. Dare not lower, as could not raise them again. We seem to be drifting to some terrible doom. Mate now more demoralised than either of men. His stronger nature seems to have worked inwardly against himself. Men are beyond fear, working stolidly and patiently, with minds made up to worst.",
		after:  "They are Russian, he Roumanian. 2 August, midnight. Woke up from few minutes’ sleep by hearing a cry, seemingly outside my port. Could see nothing in fog. Rushed on deck, and ran against mate. Tells me heard cry and ran, but no sign of man on watch. One more gone. Lord, help us! Mate says we must be past Straits of Dover, as in a moment of fog lifting he saw North Foreland, just as"},
	{book: "frank", track: 23, start: 867.5, end: 950.6, chapter: "Chapter 20", similarity: 0.662,
		before: "was then rising. But it refreshed me and filled me with such agreeable sensations that I resolved to prolong my stay on the water, and fixing the rudder in a direct position, stretched myself at the bottom of the boat. Clouds hid the moon, everything was obscure, and I heard only the sound of the boat as its keel cut through the waves; the murmur lulled me, and in a short time I slept soundly.",
		text:   "I do not know how long I remained in this situation, but when I awoke I found that the sun had already mounted considerably. The wind was high, and the waves continually threatened the safety of my little skiff. I found that the wind was northeast and must have driven me far from the coast from which I had embarked. I endeavoured to change my course but quickly found that if I again made the attempt the boat would be instantly filled with water. Thus situated, my only resource was to drive before the wind. I confess that I felt a few sensations of terror. I had no compass with me and was so slenderly acquainted with the geography of this part of the world that the sun was of little benefit to me. I might be driven into the wide Atlantic and feel all the tortures of starvation or be swallowed up in the immeasurable waters that roared and buffeted around me. I had already been out many hours and felt the torment of a burning thirst, a prelude to my other sufferings. I looked on the heavens, which were covered by clouds that flew before the wind, only to be replaced by others; I looked upon the sea; it was to be my grave.",
		after:  "“Fiend,” I exclaimed, “your task is already fulfilled!” I thought of Elizabeth, of my father, and of Clerval, all left behind, on whom the monster might satisfy his sanguinary and merciless passions. This idea plunged me into a reverie so despairing and frightful that even now, when the scene is on the point of closing before me for ever, I shudder to reflect on it. Some hours passed thus; but by degrees, as the sun"},
}

func (b demoPassageBook) file(track int) string {
	name := b.dir[strings.LastIndex(b.dir, "/")+1:]
	if b.tracks == 1 {
		return b.dir + "/" + name + ".m4b"
	}
	return fmt.Sprintf("%s/%s - %02d.mp3", b.dir, name, track+1)
}

// demoChunkID makes a stable chunk id: hit i, part 0 before, 1 the passage, 2
// after it.
func demoChunkID(i, part int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%011d%d", i+1, part)
}

func (h demoPassageHit) result(i, part int) db.SearchResultWithMetadata {
	r := db.SearchResultWithMetadata{
		ID: demoChunkID(i, part), ChunkID: demoChunkID(i, part),
		FilePath: demoPassageBooks[h.book].file(h.track), ChunkIndex: 10 + part, ChapterTitle: h.chapter,
	}
	switch part {
	case 0:
		r.Content, r.StartSec, r.EndSec = h.before, max(0, h.start-40), h.start
	case 1:
		r.Content, r.StartSec, r.EndSec = h.text, h.start, h.end
	default:
		r.Content, r.StartSec, r.EndSec = h.after, h.end, h.end+40
	}
	return r
}

// errDemoSearch is what the search-flaky scenario's first search fails with.
var errDemoSearch = errors.New("the database did not answer (demo)")

// searchPassages runs a demo search over demoPassageHits. The empty scenario
// has no library; search-flaky fails the first search, so an error and the
// retry after it can both be seen.
func (d demoDB) searchPassages(limit int, match func(demoPassageHit) (rank float64, ok bool)) ([]db.SearchResultWithMetadata, error) {
	if d.scenario == "empty" {
		return nil, nil
	}
	if d.searches != nil && d.searches.Add(1) == 1 && d.scenario == "search-flaky" {
		return nil, errDemoSearch
	}
	var out []db.SearchResultWithMetadata
	for i, h := range demoPassageHits {
		rank, ok := match(h)
		if !ok || len(out) >= limit {
			continue
		}
		r := h.result(i, 1)
		r.Similarity = rank
		out = append(out, r)
	}
	return out, nil
}

// Search returns the demo passages whatever the query: the demo has no
// embeddings to compare with.
func (d demoDB) Search(_ context.Context, _ string, limit int, threshold float64) ([]db.SearchResultWithMetadata, error) {
	return d.searchPassages(limit, func(h demoPassageHit) (float64, bool) { return h.similarity, h.similarity >= threshold })
}

// TextSearch finds the query in the demo passages, folded as the database does.
// Like the real one it reports a small trigram rank in Similarity.
func (d demoDB) TextSearch(_ context.Context, query string, limit int) ([]db.SearchResultWithMetadata, error) {
	out, err := d.searchPassages(limit, func(h demoPassageHit) (float64, bool) { return 0.05, foldMatchRune(h.text, query) >= 0 })
	if err != nil || d.scenario == "empty" {
		return out, err
	}
	for i, c := range demoReading {
		if len(out) < limit && foldMatchRune(c.text, query) >= 0 {
			r := demoReadingResult(i)
			r.Similarity = 0.05
			out = append(out, r)
		}
	}
	return out, nil
}

// GetChunkContext returns a demo chunk with the text on either side of it.
func (demoDB) GetChunkContext(_ context.Context, chunkID string, window int) ([]db.SearchResultWithMetadata, error) {
	if out := demoReadingContext(chunkID, window); out != nil {
		return out, nil
	}
	for i, h := range demoPassageHits {
		if demoChunkID(i, 1) != chunkID {
			continue
		}
		out := []db.SearchResultWithMetadata{h.result(i, 0), h.result(i, 1), h.result(i, 2)}
		return slices.DeleteFunc(out, func(r db.SearchResultWithMetadata) bool {
			return r.Content == "" || (window == 0 && r.ID != chunkID)
		}), nil
	}
	return nil, fmt.Errorf("find chunk %q: %w", chunkID, pgx.ErrNoRows)
}

// demoPassageTracks lists the files of a demo passage book, nil for any other
// directory.
func demoPassageTracks(dir string) []db.RecentJob {
	for _, b := range demoPassageBooks {
		if b.dir != dir {
			continue
		}
		tracks := make([]db.RecentJob, b.tracks)
		for i := range tracks {
			tracks[i] = db.RecentJob{ID: fmt.Sprintf("%s#%d", dir, i), FilePath: b.file(i), Status: "pending", UpdatedAt: time.Now()}
			if i != b.untimed {
				secs := b.secs
				tracks[i].Status, tracks[i].DurationSeconds = "done", &secs
			}
		}
		return tracks
	}
	return nil
}
