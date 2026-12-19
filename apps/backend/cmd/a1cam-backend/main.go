package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/httpapi"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/media"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/mediamtx"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

var version = "0.0.0-dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	restoreBackup := flag.String("restore-backup", "", "restore SQLite database from a .db.zst backup file and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("a1cam-backend %s\n", version)
		return
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	dbPath := filepath.Join(cfg.DataDir, "a1cam.db")
	if *restoreBackup != "" {
		if err := store.RestoreZstd(*restoreBackup, dbPath); err != nil {
			fmt.Fprintf(os.Stderr, "restore failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("restored %s -> %s\n", *restoreBackup, dbPath)
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		logger.Error("failed to open sqlite store", "error", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	if err := bootstrapAdmin(ctx, st, cfg, logger); err != nil {
		logger.Error("admin bootstrap failed", "error", err)
		os.Exit(1)
	}

	mediaStore, err := storage.NewFromConfig(cfg.Storage)
	if err != nil {
		logger.Error("failed to initialize media store", "driver", cfg.Storage.Driver, "error", err)
		os.Exit(1)
	}

	tokens := auth.NewTokenManager(cfg.InternalMTXToken)
	h := hub.New(tokens, cfg.SRTPublicAddr, cfg.SRTPassphrase, cfg.IdleGrace, cfg.OfflineGrace, logger)
	alertEng := alerts.NewEngine(st, logger, h.Broadcast)
	mtxClient := mediamtx.NewClient(cfg.MediaMTXAPIURL, cfg.InternalMTXToken)
	mediaMgr := media.NewManager(media.Options{
		Store:            st,
		MediaStore:       mediaStore,
		Hub:              h,
		Tokens:           tokens,
		Alerts:           alertEng,
		Transcoder:       media.NewFFmpeg(cfg.FFmpegBin),
		StagingDir:       cfg.Storage.StagingDir,
		KeyPrefix:        cfg.Storage.OCIKeyPrefix,
		QuotaGB:          cfg.Storage.QuotaGB,
		RTSPBaseURL:      cfg.MediaMTXRTSPURL,
		InternalMTXToken: cfg.InternalMTXToken,
		Logger:           logger,
	})

	h.SetHooks(hub.Hooks{
		OnPrintEvent: func(ev hub.PrintEvent) {
			mediaMgr.HandlePrintEvent(ctx, ev)
			switch ev.Kind {
			case hub.PrintStarted:
				_, _ = alertEng.Fire(ctx, ev.Camera.ID, "print_started", "print_started:"+ev.Camera.ID,
					fmt.Sprintf("%s started printing %s", ev.Camera.Name, ev.State.SubtaskName), 5*time.Minute)
			case hub.PrintFinished:
				_, _ = alertEng.Fire(ctx, ev.Camera.ID, "print_finished", "print_finished:"+ev.Camera.ID,
					fmt.Sprintf("%s finished printing %s", ev.Camera.Name, ev.State.SubtaskName), 2*time.Minute)
			case hub.PrintFailed:
				_, _ = alertEng.Fire(ctx, ev.Camera.ID, "print_failed", "print_failed:"+ev.Camera.ID,
					fmt.Sprintf("%s print FAILED (%s)", ev.Camera.Name, ev.State.SubtaskName), 2*time.Minute)
			}
		},
		OnTelemetry: func(cam store.Camera, tel protocol.PiTelemetry) {
			if tel.CPUTempC >= 72.0 {
				_, _ = alertEng.Fire(ctx, cam.ID, "pi_overheat", "overheat:"+cam.ID,
					fmt.Sprintf("%s Pi Zero 2 W CPU temperature high: %.1f°C", cam.Name, tel.CPUTempC), 15*time.Minute)
			}
			if tel.UnderVoltage || tel.ThrottledNow {
				_, _ = alertEng.Fire(ctx, cam.ID, "pi_throttled", "throttled:"+cam.ID,
					fmt.Sprintf("%s Pi Zero 2 W throttling detected (flags=0x%x)", cam.Name, tel.ThrottledFlags), 30*time.Minute)
			}
		},
		OnOnlineChange: func(cam store.Camera, online bool) {
			if online {
				_, _ = alertEng.Fire(ctx, cam.ID, "camera_online", "online:"+cam.ID,
					fmt.Sprintf("%s is back online", cam.Name), 2*time.Minute)
			} else {
				_, _ = alertEng.Fire(ctx, cam.ID, "camera_offline", "offline:"+cam.ID,
					fmt.Sprintf("%s went offline", cam.Name), 10*time.Minute)
			}
		},
	})

	// Background workers
	go h.RunMaintenance(ctx)
	go mediaMgr.RunStagingWatcher(ctx)
	go runSessionPruner(ctx, st)
	if cfg.BackupEnabled {
		go runDailyBackupLoop(ctx, mediaMgr, logger)
	}

	api := httpapi.NewServer(httpapi.Dependencies{
		Version:    version,
		Config:     cfg,
		Store:      st,
		MediaStore: mediaStore,
		Tokens:     tokens,
		Hub:        h,
		Media:      mediaMgr,
		MediaMTX:   mtxClient,
		Alerts:     alertEng,
		Logger:     logger,
	})

	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Info("starting a1cam-backend",
			"version", version,
			"addr", cfg.HTTPAddr,
			"storage_driver", mediaStore.Driver(),
			"storage_quota_gb", cfg.Storage.QuotaGB,
			"idle_grace", cfg.IdleGrace.String(),
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server failed", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down a1cam-backend")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		os.Exit(1)
	}
}

func bootstrapAdmin(ctx context.Context, st *store.Store, cfg config.Config, logger *slog.Logger) error {
	count, err := st.CountUsers(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	password := cfg.AdminPassword
	generated := false
	if password == "" {
		var err error
		password, _, err = auth.GenerateSessionToken()
		if err != nil {
			return err
		}
		password = password[:20]
		generated = true
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return fmt.Errorf("hash bootstrap admin password: %w", err)
	}
	created, err := st.EnsureBootstrapUser(ctx, cfg.AdminUser, hash)
	if err != nil {
		return err
	}
	if created {
		if generated {
			logger.Warn("bootstrapped initial admin user with generated password (set A1CAM_ADMIN_PASSWORD in production)",
				"username", cfg.AdminUser,
				"generated_password", password,
			)
		} else {
			logger.Info("bootstrapped initial admin user", "username", cfg.AdminUser)
		}
	}
	return nil
}

func runSessionPruner(ctx context.Context, st *store.Store) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = st.PruneExpiredSessions(ctx)
		}
	}
}

func runDailyBackupLoop(ctx context.Context, mgr *media.Manager, logger *slog.Logger) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := mgr.RunDailyBackup(ctx); err != nil {
				logger.Warn("daily sqlite backup failed", "error", err)
			}
		}
	}
}

func parseLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
