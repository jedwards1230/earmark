// Command quality is earmark's quality bench: final transcript text against
// Project Gutenberg, and search on fixed query sets (docs/QUALITY_BENCH.md).
//
// It lives inside the earmark module so it measures the code it is built from:
// the worker's chunker (worker.PristineChunks), its correction replay
// (worker.ReplayCorrections: overlay, recasing, anchors), the overlay read
// (db.ReadCorrectionOverlay), the schema (db.New migrates the bench database)
// and the search methods the MCP tools call (db.Search, db.SearchInBook,
// db.TextSearch, db.TextSearchInBook). Nothing is copied, so a change to any
// of them is what the next run measures.
//
// The Python driver (run.py) runs the steps in order; each is also a
// subcommand here:
//
//	export        read the bench's books from a source database (read-only)
//	build         chunk + replay corrections with this build's worker code
//	search        index the built chunks into a scratch database, run every query
//	load-queries  import a JSONL query set into bench_queries (dry run unless --yes)
//	record-run    append a scored report to bench_runs (dry run unless --yes)
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: quality <export|build|search|load-queries|record-run> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "export":
		err = cmdExport(os.Args[2:])
	case "build":
		err = cmdBuild(os.Args[2:])
	case "search":
		err = cmdSearch(os.Args[2:])
	case "load-queries":
		err = cmdLoadQueries(os.Args[2:])
	case "record-run":
		err = cmdRecordRun(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "quality:", err)
		os.Exit(1)
	}
}
