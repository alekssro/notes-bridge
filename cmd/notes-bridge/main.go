package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/alekssro/notes-bridge/internal/config"
	"github.com/alekssro/notes-bridge/internal/lifeos"
	"github.com/alekssro/notes-bridge/internal/notes"
	"github.com/alekssro/notes-bridge/internal/remarkable"
	"github.com/alekssro/notes-bridge/internal/scanner"
	"github.com/alekssro/notes-bridge/internal/server"
	"github.com/alekssro/notes-bridge/internal/state"
)

var version = "dev"

func main() {
	onceScan := flag.Bool("once-scan", false, "Run Obsidian vault scan once and exit")
	onceRm := flag.Bool("once-remarkable", false, "Run reMarkable ingest once and exit")
	rmSourceDir := flag.String("rm-source-dir", "", "Local xochitl directory for one-shot reMarkable ingest")
	dryRun := flag.Bool("dry-run", false, "Scan/ingest without writing vault notes or posting to Life OS")
	flag.Parse()

	cfg := config.Load()
	if cfg.VaultDir == "" && !*dryRun {
		log.Fatal("VAULT_DIR is required")
	}

	statePath := filepath.Join(cfg.StateDir, "state.json")
	st, err := state.Load(statePath)
	if err != nil {
		log.Fatalf("failed to load state from %s: %v", statePath, err)
	}

	client := lifeos.NewClient(cfg.LifeOSURL, cfg.LifeOSAPIKey)
	writer := notes.NewWriter(cfg.VaultDir, cfg.DailyDir, cfg.InboxDir, cfg.Location)
	sc := scanner.New(cfg, st, client)
	rm := remarkable.New(cfg, st, client)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *onceScan {
		res, err := sc.ScanOnce(ctx, *dryRun)
		if err != nil {
			log.Fatalf("scan failed: %v", err)
		}
		log.Printf("[notes-bridge] scan done: %+v", res)
		return
	}

	if *onceRm {
		res, err := rm.Run(ctx, *rmSourceDir, *dryRun)
		if err != nil {
			log.Fatalf("remarkable ingest failed: %v", err)
		}
		log.Printf("[notes-bridge] remarkable done: %+v", res)
		return
	}

	// Background vault scanner loop
	if cfg.VaultScanInterval > 0 {
		go func() {
			runScan := func() {
				res, err := sc.ScanOnce(ctx, false)
				if err != nil {
					log.Printf("[scanner] error: %v", err)
					return
				}
				if res.FilesChanged > 0 || res.PendingFlushed > 0 {
					log.Printf("[scanner] %+v", res)
				}
			}
			runScan()
			ticker := time.NewTicker(cfg.VaultScanInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					runScan()
				}
			}
		}()
	}

	// Background reMarkable ingest loop (when RM_SYNC_INTERVAL > 0 and RM_HOST is set)
	if cfg.RmSyncInterval > 0 && cfg.RmHost != "" {
		go func() {
			ticker := time.NewTicker(cfg.RmSyncInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					res, err := rm.Run(ctx, "", false)
					if err != nil {
						log.Printf("[rm-ingest] error: %v", err)
					} else if res.NotesWritten > 0 || res.PendingFlushed > 0 {
						log.Printf("[rm-ingest] %+v", res)
					}
				}
			}
		}()
	}

	srv := server.New(cfg.NotesBridgeToken, writer, sc, rm)
	srv.SetVersion(version)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	log.Printf("[notes-bridge] v%s listening on %s (vault=%s)", version, cfg.ListenAddr, cfg.VaultDir)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http server error: %v", err)
	}
}
