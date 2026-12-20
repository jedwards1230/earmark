package main

import (
	"log"
	"os"

	"github.com/jedwards1230/earmark/cmd"
	"github.com/jedwards1230/earmark/cmd/audit"
	"github.com/jedwards1230/earmark/cmd/backfill"
	"github.com/jedwards1230/earmark/cmd/batch"
	"github.com/jedwards1230/earmark/cmd/chunkcount"
	"github.com/jedwards1230/earmark/cmd/decide"
	"github.com/jedwards1230/earmark/cmd/eval"
	"github.com/jedwards1230/earmark/cmd/labels"
	"github.com/jedwards1230/earmark/cmd/lexicon"
	"github.com/jedwards1230/earmark/cmd/list"
	"github.com/jedwards1230/earmark/cmd/mcp"
	"github.com/jedwards1230/earmark/cmd/models"
	"github.com/jedwards1230/earmark/cmd/monitor"
	"github.com/jedwards1230/earmark/cmd/prunechunks"
	"github.com/jedwards1230/earmark/cmd/prunefncalls"
	"github.com/jedwards1230/earmark/cmd/reanchor"
	"github.com/jedwards1230/earmark/cmd/requeue"
	"github.com/jedwards1230/earmark/cmd/scan"
	"github.com/jedwards1230/earmark/cmd/search"
	"github.com/jedwards1230/earmark/cmd/serve"
	"github.com/jedwards1230/earmark/cmd/version"
)

func main() {
	rootCmd := cmd.GetRootCmd()

	// Add all commands to root
	rootCmd.AddCommand(monitor.MonitorCmd)
	rootCmd.AddCommand(serve.ServeCmd)
	rootCmd.AddCommand(list.ListCmd)
	rootCmd.AddCommand(search.SearchCmd)
	rootCmd.AddCommand(requeue.RequeueCmd)
	rootCmd.AddCommand(reanchor.ReanchorCmd)
	rootCmd.AddCommand(eval.EvalCmd)
	rootCmd.AddCommand(scan.ScanCmd)
	rootCmd.AddCommand(decide.DecideCmd)
	rootCmd.AddCommand(models.ModelsCmd)
	rootCmd.AddCommand(audit.AuditCmd)
	rootCmd.AddCommand(labels.LabelsCmd)
	rootCmd.AddCommand(lexicon.LexiconCmd)
	rootCmd.AddCommand(prunechunks.PruneChunksCmd)
	rootCmd.AddCommand(chunkcount.ChunkCountCmd)
	rootCmd.AddCommand(prunefncalls.PruneFnCallsCmd)
	rootCmd.AddCommand(batch.BatchCmd)
	rootCmd.AddCommand(backfill.BackfillCmd)
	rootCmd.AddCommand(mcp.MCPCmd)
	rootCmd.AddCommand(version.VersionCmd)

	if err := rootCmd.Execute(); err != nil {
		log.Printf("Error executing command: %v", err)
		os.Exit(1)
	}
}
