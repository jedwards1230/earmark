package mcp

import (
	"fmt"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
)

// This file is the library of the `classics` demo scenario: public-domain
// titles only, enough of them to browse, with the books of demo_passages.go
// among them. Lengths and word counts are made up.

// demoBooks returns the scenario's library.
func (d demoDB) demoBooks() []db.BookSummary {
	if d.scenario == "classics" {
		return demoClassics()
	}
	return demoBooks()
}

func demoClassics() []db.BookSummary {
	type classic struct {
		title, author, series string
		hours                 float64
		words, files          int
	}
	list := []classic{
		{"A Study in Scarlet", "Arthur Conan Doyle", "Sherlock Holmes #1", 4.7, 43440, 1},
		{"The Sign of the Four", "Arthur Conan Doyle", "Sherlock Holmes #2", 4.6, 43110, 1},
		{"The Adventures of Sherlock Holmes", "Arthur Conan Doyle", "Sherlock Holmes #3", 11.1, 104480, 12},
		{"The Memoirs of Sherlock Holmes", "Arthur Conan Doyle", "Sherlock Holmes #4", 9.3, 87300, 11},
		{"The Hound of the Baskervilles", "Arthur Conan Doyle", "Sherlock Holmes #5", 6.2, 59140, 1},
		{"The Return of Sherlock Holmes", "Arthur Conan Doyle", "Sherlock Holmes #6", 11.9, 112200, 13},
		{"The Valley of Fear", "Arthur Conan Doyle", "Sherlock Holmes #7", 6.3, 57700, 1},
		{"A Princess of Mars", "Edgar Rice Burroughs", "Barsoom #1", 7.1, 67200, 1},
		{"The Gods of Mars", "Edgar Rice Burroughs", "Barsoom #2", 8.4, 79800, 1},
		{"The Warlord of Mars", "Edgar Rice Burroughs", "Barsoom #3", 5.9, 56900, 1},
		{"The Wonderful Wizard of Oz", "L. Frank Baum", "Oz #1", 4.1, 39600, 1},
		{"The Marvelous Land of Oz", "L. Frank Baum", "Oz #2", 4.3, 40700, 1},
		{"Ozma of Oz", "L. Frank Baum", "Oz #3", 4.4, 41200, 1},
		{"The Three Musketeers", "Alexandre Dumas", "D’Artagnan #1", 24.6, 229600, 1},
		{"Twenty Years After", "Alexandre Dumas", "D’Artagnan #2", 26.1, 242100, 1},
		{"Middlemarch", "George Eliot", "", 33.9, 317800, 1},
		{"Pride and Prejudice", "Jane Austen", "", 12.6, 122200, 61},
		{"War and Peace", "Leo Tolstoy", "", 60.6, 338200, 365},
	}
	now := time.Now()
	books := make([]db.BookSummary, 0, len(list)+len(demoPassageBooks))
	add := func(b db.BookSummary, hours float64, words int) {
		secs, chunks := hours*3600, words/400
		b.DurationSeconds, b.WordCount, b.EmbedChunkCount = &secs, &words, &chunks
		b.LastUpdated = now.Add(-time.Duration(len(books)+1) * time.Hour)
		books = append(books, b)
	}
	for i, c := range list {
		name := fmt.Sprintf("%s [B0000001%02d]", c.title, i)
		b := db.BookSummary{Dir: "/books/audio-libation/" + c.author + "/" + name, Total: c.files, Done: c.files}
		b.SamplePath = b.Dir + "/" + name + ".m4b"
		if c.series != "" {
			b.Series = &c.series
		}
		if c.title == "War and Peace" { // still being transcribed
			b.Done, b.Failed, b.Pending = 219, 1, 145
		}
		add(b, c.hours, c.words)
	}
	for _, p := range []struct {
		key   string
		words int
	}{{"moby", 212400}, {"crusoe", 121700}, {"sea", 102300}, {"frank", 75100}, {"drac", 161300}} {
		pb := demoPassageBooks[p.key]
		b := db.BookSummary{Dir: pb.dir, SamplePath: pb.file(0), Total: pb.tracks, Done: pb.tracks}
		if pb.untimed >= 0 {
			b.Done, b.Pending = b.Done-1, 1
		}
		add(b, float64(b.Done)*pb.secs/3600, p.words)
	}
	return books
}
