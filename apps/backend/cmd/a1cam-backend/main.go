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
	"strings"
	"syscall"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/httpapi"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/media"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/mediamtx"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

var version = "0.0.0-dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

func run() error {
	showVersion := flag.Bool("version", false, "print version and exit")
	restoreBackup := flag.String("restore-backup", "", "restore SQLite database from a .db.zst backup file and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("a1cam-backend %s\n", version)
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config error: %w", err)
	}

	dbPath := filepath.Join(cfg.DataDir, "a1cam.db")
	if *restoreBackup != "" {
		if err := store.RestoreZstd(*restoreBackup, dbPath); err != nil {
			return fmt.Errorf("restore failed: %w", err)
		}
		fmt.Printf("restored %s -> %s\n", *restoreBackup, dbPath)
		return nil
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	workerCtx, cancelWorkers := context.WithCancel(context.Background())
	defer cancelWorkers()

	st, err := store.Open(workerCtx, dbPath)
	if err != nil {
		logger.Error("failed to open sqlite store", "error", err)
		return err
	}
	defer func() { _ = st.Close() }()

	if err := bootstrapAdmin(workerCtx, st, cfg, logger); err != nil {
		logger.Error("admin bootstrap failed", "error", err)
		return err
	}

	mediaStore, err := storage.NewFromConfig(cfg.Storage)
	if err != nil {
		logger.Error("failed to initialize media store", "driver", cfg.Storage.Driver, "error", err)
		return err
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
		Transcoder:       media.NewFFmpeg(cfg.FFmpegBin, cfg.InternalMTXToken),
		StagingDir:       cfg.Storage.StagingDir,
		KeyPrefix:        cfg.Storage.OCIKeyPrefix,
		QuotaGB:          cfg.Storage.QuotaGB,
		RTSPBaseURL:      cfg.MediaMTXRTSPURL,
		InternalMTXToken: cfg.InternalMTXToken,
		BackupKeepDays:   cfg.BackupKeepDays,
		Logger:           logger,
	})

	h.SetHooks(hub.Hooks{
		OnFrameResult: func(_ store.Camera, requestID string, res protocol.FrameResultPayload) {
			mediaMgr.HandleFrameResult(requestID, res)
		},
		OnPrintEvent: func(ev hub.PrintEvent) {
			mediaMgr.HandlePrintEvent(workerCtx, ev)
			switch ev.Kind {
			case hub.PrintStarted:
				_, _ = alertEng.FireRule(workerCtx, ev.Camera.ID, protocol.AlertRulePrintStarted, "print_started:"+ev.Camera.ID,
					formatPrintMessage(ev.Camera.Name, "started printing", ev.State.SubtaskName))
			case hub.PrintFinished:
				_, _ = alertEng.FireRule(workerCtx, ev.Camera.ID, protocol.AlertRulePrintFinished, "print_finished:"+ev.Camera.ID,
					formatPrintMessage(ev.Camera.Name, "finished printing", ev.State.SubtaskName))
			case hub.PrintFailed:
				_, _ = alertEng.FireRule(workerCtx, ev.Camera.ID, protocol.AlertRulePrintFailed, "print_failed:"+ev.Camera.ID,
					formatPrintFailedMessage(ev.Camera.Name, ev.State.SubtaskName))
			}
		},
		OnTelemetry: func(cam store.Camera, tel protocol.PiTelemetry) {
			overheatThreshold := 72.0
			overheatEnabled := true
			if rule, rErr := alertEng.GetRule(workerCtx, protocol.AlertRulePiOverheat); rErr == nil {
				overheatEnabled = rule.Enabled
				if rule.ThresholdValue != nil {
					overheatThreshold = *rule.ThresholdValue
				}
			}
			if overheatEnabled && tel.CPUTempC >= overheatThreshold {
				_, _ = alertEng.FireRule(workerCtx, cam.ID, protocol.AlertRulePiOverheat, "overheat:"+cam.ID,
					fmt.Sprintf("%s Pi Zero 2 W CPU temperature high: %.1f°C", cam.Name, tel.CPUTempC))
			}
			if tel.UnderVoltage || tel.ThrottledNow {
				_, _ = alertEng.FireRule(workerCtx, cam.ID, protocol.AlertRulePiThrottled, "throttled:"+cam.ID,
					fmt.Sprintf("%s Pi Zero 2 W throttling detected (flags=0x%x)", cam.Name, tel.ThrottledFlags))
			}
		},
		OnOnlineChange: func(cam store.Camera, online bool) {
			if online {
				_, _ = alertEng.FireRule(workerCtx, cam.ID, protocol.AlertRuleCameraOnline, "online:"+cam.ID,
					fmt.Sprintf("%s is back online", cam.Name))
			} else {
				_, _ = alertEng.FireRule(workerCtx, cam.ID, protocol.AlertRuleCameraOffline, "offline:"+cam.ID,
					fmt.Sprintf("%s went offline", cam.Name))
			}
		},
	})

	// Background workers decoupled from immediate signal cancellation.
	go h.RunMaintenance(workerCtx)
	go mediaMgr.RunStagingWatcher(workerCtx)
	go runSessionPruner(workerCtx, st)
	if cfg.BackupEnabled {
		go runDailyBackupLoop(workerCtx, mediaMgr, logger)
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

	serverErrCh := make(chan error, 1)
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
			serverErrCh <- err
			stop()
			return
		}
		serverErrCh <- nil
	}()

	<-sigCtx.Done()
	logger.Info("shutting down a1cam-backend")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var shutdownErrs []error
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server graceful shutdown failed", "error", err)
		shutdownErrs = append(shutdownErrs, err)
	}

	h.Close()
	cancelWorkers()

	if err := mediaMgr.Shutdown(shutdownCtx); err != nil {
		logger.Error("media manager graceful drain failed", "error", err)
		shutdownErrs = append(shutdownErrs, err)
	}

	if srvErr := <-serverErrCh; srvErr != nil {
		shutdownErrs = append(shutdownErrs, srvErr)
	}

	return errors.Join(shutdownErrs...)
}

func formatPrintMessage(camName, verb, subtask string) string {
	sub := strings.TrimSpace(subtask)
	if sub == "" {
		return fmt.Sprintf("%s %s", camName, verb)
	}
	return fmt.Sprintf("%s %s %s", camName, verb, sub)
}

func formatPrintFailedMessage(camName, subtask string) string {
	sub := strings.TrimSpace(subtask)
	if sub == "" {
		return fmt.Sprintf("%s print FAILED", camName)
	}
	return fmt.Sprintf("%s print FAILED (%s)", camName, sub)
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
