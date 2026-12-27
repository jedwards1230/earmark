package mcp

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	elog "github.com/jedwards1230/earmark/internal/log"
	"github.com/jedwards1230/earmark/internal/mcp"
	"github.com/jedwards1230/earmark/internal/runnerfollow"
	"github.com/jedwards1230/earmark/internal/telemetry"
	"github.com/jedwards1230/earmark/internal/version"
	"github.com/spf13/cobra"
)

var MCPCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Start the Model Context Protocol (MCP) server",
	Long: `Start the MCP server for earmark audiobook transcription service.

The MCP server provides tools for AI assistant integration with audiobook search and browsing capabilities.

Environment Variables:
  MCP_TRANSPORT: Transport type - "stdio" (default) or "http"
  MCP_HTTP_ADDR: HTTP server address (default ":8081")

Examples:
  # Start with stdio transport (default)
  earmark mcp

  # Start with HTTP transport
  MCP_TRANSPORT=http earmark mcp

  # Start with custom HTTP address
  MCP_TRANSPORT=http MCP_HTTP_ADDR=:9000 earmark mcp

  # Serve only the status dashboard with synthetic data and NO database
  # (for local UI work / visual verification — see AGENTS.md)
  earmark mcp --demo`,
	Run: runMCP,
}

var demoMode bool

func init() {
	MCPCmd.Flags().BoolVar(&demoMode, "demo", false,
		"Serve the status dashboard with synthetic data and no database connection")
}

func runMCP(cmd *cobra.Command, args []string) {
	// Demo mode: serve the dashboard over HTTP with synthetic data, no DB.
	// Useful for iterating on the UI and for AI-agent visual verification.
	if demoMode {
		addr := os.Getenv("MCP_HTTP_ADDR")
		if addr == "" {
			addr = ":8081"
		}
		fmt.Printf("Starting earmark DEMO dashboard on %s (synthetic data, no database)\n", addr)
		fmt.Printf("  Dashboard: http://localhost%s/\n", addr)
		if err := mcp.StartDemoDashboard(addr); err != nil {
			log.Fatalf("Failed to start demo dashboard: %v", err)
		}
		return
	}

	// Set before anything logs — config and the DB connect already do.
	configureLogOutput(os.Getenv("MCP_TRANSPORT"), os.Stderr)

	// Load configuration
	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Initialize database connection
	database, err := db.New(cfg)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer database.Close()

	// Search embeds queries with the embed step's effective model (CONTRACT
	// §2.20): follow the model_settings row, re-read every 30 s.
	// The first apply is synchronous, so no query is served with the env
	// embedder while an embed row is set; a failure is logged and search
	// keeps the env embedder (shown on the Models page).
	if _, err := database.ApplyEmbedSettings(context.Background(), database, cfg); err != nil {
		log.Printf("ERROR: embed model setting not applied; search uses the env embedder: %v", err)
	}
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go database.WatchEmbedSettings(watchCtx, database, cfg, db.ModelSettingsRefresh)

	// Determine transport from env; default to stdio.
	// Do NOT set the env var globally — read it once and pass it through.
	transport := os.Getenv("MCP_TRANSPORT")
	if transport == "" {
		transport = "stdio"
	}

	// RUNNER_FOLLOW_SERVER_VERSION (CONTRACT §1.4 "Following the server
	// version"): the HTTP server — the deployed pod that also serves the
	// runner API — requests its own release tag as the runner's desired
	// version, at startup and every runnerfollow.Interval. A stdio server is a
	// local client session and never writes runner_control.
	if cfg.RunnerFollowServerVersion {
		if transport == "http" {
			go runnerfollow.Run(watchCtx, database, version.Version, runnerfollow.Interval)
		} else {
			log.Printf("RUNNER_FOLLOW_SERVER_VERSION ignored: only the http transport follows (transport %q)", transport)
		}
	}

	// Startup diagnostics: write to stderr for stdio transport so we don't
	// corrupt the JSON-RPC framing on stdout; write to stdout for http.
	diag := func(format string, a ...interface{}) {
		if transport == "stdio" {
			fmt.Fprintf(os.Stderr, format+"\n", a...)
		} else {
			fmt.Printf(format+"\n", a...)
		}
	}

	diag("Starting MCP server for earmark...")
	diag("Available tools:")
	diag("  - semantic_search_audiobooks: Search using semantic similarity")
	diag("  - text_search_audiobooks: Search using trigram keyword match")
	diag("  - show_passages: Show search hits to the user, grouped by book (MCP App)")
	diag("  - show_transcript: Open a transcript at a passage for the user to read (MCP App)")
	diag("  - list_books: Library inventory (flat or author tree)")
	diag("  - show_library: Show the library to the user, by series (MCP App)")
	diag("  - get_transcript: Read a track's full transcript (corrected chunks when reviewed corrections exist, else ASR segments; paginated)")
	diag("  - get_chunk_context: Surrounding chunks around a search hit")
	diag("")
	diag("Transport: %s", transport)
	if transport == "http" {
		addr := cfg.MCPHTTPAddr
		if addr == "" {
			addr = ":8081"
		}
		diag("HTTP Address: %s", addr)
	}
	diag("")

	// OpenTelemetry (CONTRACT §2.16), from the OTEL_* environment only. A
	// setup error is logged, never fatal.
	tel, err := telemetry.Setup(context.Background())
	if err != nil {
		diag("WARNING: OpenTelemetry disabled: %v", err)
	}
	// Flush buffered spans and metrics on SIGINT/SIGTERM, then exit: the
	// transports below have no graceful-stop path of their own.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			diag("OpenTelemetry shutdown: %v", err)
		}
		os.Exit(0)
	}()

	// Start the MCP service
	err = mcp.StartMCPServiceWithTelemetry(database, cfg, tel)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if serr := tel.Shutdown(shutdownCtx); serr != nil {
		diag("OpenTelemetry shutdown: %v", serr)
	}
	if err != nil {
		log.Fatalf("Failed to start MCP service: %v", err)
	}
}

// configureLogOutput sends every internal/log line to stderr when the MCP
// transport is stdio (the default, transport ""), because stdout carries the
// JSON-RPC stream there; internal/log otherwise writes to stdout.
func configureLogOutput(transport string, stderr io.Writer) {
	if transport == "" || transport == "stdio" {
		elog.SetOutput(stderr)
	}
}
