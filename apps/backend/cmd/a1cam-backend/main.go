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

	loopCtx, cancelLoops := context.WithCancel(context.Background())
	defer cancelLoops()

	hookCtx, cancelHooks := context.WithCancel(context.Background())
	defer cancelHooks()

	st, err := store.Open(loopCtx, dbPath)
	if err != nil {
		logger.Error("failed to open sqlite store", "error", err)
		return err
	}
	defer func() { _ = st.Close() }()

	if err := bootstrapAdmin(loopCtx, st, cfg, logger); err != nil {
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

	logAlertErr := func(rule protocol.AlertRuleKey, err error) {
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn("alert dispatch failed", "rule", rule, "error", err)
		}
	}

	h.SetHooks(hub.Hooks{
		OnFrameResult: func(_ store.Camera, requestID string, res protocol.FrameResultPayload) {
			mediaMgr.HandleFrameResult(requestID, res)
		},
		OnPrintEvent: func(ev hub.PrintEvent) {
			mediaMgr.HandlePrintEvent(hookCtx, ev)
			switch ev.Kind {
			case hub.PrintStarted:
				_, err := alertEng.FireRuleAsync(hookCtx, ev.Camera.ID, protocol.AlertRulePrintStarted, "print_started:"+ev.Camera.ID,
					formatPrintMessage(ev.Camera.Name, "started printing", ev.State.SubtaskName))
				logAlertErr(protocol.AlertRulePrintStarted, err)
			case hub.PrintFinished:
				_, err := alertEng.FireRuleAsync(hookCtx, ev.Camera.ID, protocol.AlertRulePrintFinished, "print_finished:"+ev.Camera.ID,
					formatPrintMessage(ev.Camera.Name, "finished printing", ev.State.SubtaskName))
				logAlertErr(protocol.AlertRulePrintFinished, err)
			case hub.PrintFailed:
				_, err := alertEng.FireRuleAsync(hookCtx, ev.Camera.ID, protocol.AlertRulePrintFailed, "print_failed:"+ev.Camera.ID,
					formatPrintFailedMessage(ev.Camera.Name, ev.State.SubtaskName))
				logAlertErr(protocol.AlertRulePrintFailed, err)
			}
		},
		OnTelemetry: func(cam store.Camera, tel protocol.PiTelemetry) {
			_, err := alertEng.FireThresholdRuleAsync(hookCtx, cam.ID, protocol.AlertRulePiOverheat, "overheat:"+cam.ID, tel.CPUTempC,
				fmt.Sprintf("%s Pi Zero 2 W CPU temperature high: %.1f°C", cam.Name, tel.CPUTempC))
			logAlertErr(protocol.AlertRulePiOverheat, err)
			if tel.UnderVoltage || tel.ThrottledNow {
				_, err := alertEng.FireRuleAsync(hookCtx, cam.ID, protocol.AlertRulePiThrottled, "throttled:"+cam.ID,
					fmt.Sprintf("%s Pi Zero 2 W throttling detected (flags=0x%x)", cam.Name, tel.ThrottledFlags))
				logAlertErr(protocol.AlertRulePiThrottled, err)
			}
		},
		OnOnlineChange: func(cam store.Camera, online bool) {
			if online {
				_, err := alertEng.FireRuleAsync(hookCtx, cam.ID, protocol.AlertRuleCameraOnline, "online:"+cam.ID,
					fmt.Sprintf("%s is back online", cam.Name))
				logAlertErr(protocol.AlertRuleCameraOnline, err)
			} else {
				_, err := alertEng.FireRuleAsync(hookCtx, cam.ID, protocol.AlertRuleCameraOffline, "offline:"+cam.ID,
					fmt.Sprintf("%s went offline", cam.Name))
				logAlertErr(protocol.AlertRuleCameraOffline, err)
			}
		},
	})

	// Sweep stale crash temp files synchronously before starting background loops or HTTP server
	// so early HTTP requests using <stagingDir>/tmp cannot race with startup cleanup.
	mediaMgr.SweepStagingTmp()

	// Background scheduling loops stop immediately on shutdown while in-flight work drains separately.
	go h.RunMaintenance(loopCtx)
	go mediaMgr.RunStagingWatcher(loopCtx)
	go runSessionPruner(loopCtx, st)
	go runDailyMaintenanceLoop(loopCtx, cfg.BackupEnabled, mediaMgr, st, logger)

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

	// 1. Stop scheduling new periodic background work immediately.
	cancelLoops()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var shutdownErrs []error

	// 2. Drain active HTTP requests within a bounded 5s sub-budget so slow media downloads
	// cannot starve hub, media, or alert drain.
	httpCtx, cancelHTTP := context.WithTimeout(shutdownCtx, 5*time.Second)
	if err := httpServer.Shutdown(httpCtx); err != nil {
		logger.Error("http server graceful shutdown failed", "error", err)
		_ = httpServer.Close()
		shutdownErrs = append(shutdownErrs, err)
	}
	cancelHTTP()

	// 3. Cancel synchronous hub hook callbacks before closing hub timers, edge/browser sessions,
	// and hook queues within a bounded 3s sub-budget.
	cancelHooks()
	hubCtx, cancelHub := context.WithTimeout(shutdownCtx, 3*time.Second)
	hubDone := make(chan struct{})
	go func() {
		h.Close()
		close(hubDone)
	}()
	select {
	case <-hubDone:
	case <-hubCtx.Done():
		logger.Error("hub graceful close timed out", "error", hubCtx.Err())
		shutdownErrs = append(shutdownErrs, fmt.Errorf("hub close: %w", hubCtx.Err()))
	}
	cancelHub()

	// 4. Drain in-flight uploads, ffmpeg timelapse assemblies, backups, and quota pruning (8s budget).
	mediaCtx, cancelMedia := context.WithTimeout(shutdownCtx, 8*time.Second)
	if err := mediaMgr.Shutdown(mediaCtx); err != nil {
		logger.Error("media manager graceful drain failed", "error", err)
		shutdownErrs = append(shutdownErrs, err)
	}
	cancelMedia()

	// 5. Drain in-flight asynchronous alert webhook deliveries (4s budget).
	alertCtx, cancelAlert := context.WithTimeout(shutdownCtx, 4*time.Second)
	if err := alertEng.Shutdown(alertCtx); err != nil {
		logger.Error("alert engine graceful drain failed", "error", err)
		shutdownErrs = append(shutdownErrs, err)
	}
	cancelAlert()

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

const alertEventRetention = 30 * 24 * time.Hour

func runDailyMaintenanceLoop(ctx context.Context, backupEnabled bool, mgr *media.Manager, st *store.Store, logger *slog.Logger) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			workCtx := mgr.WorkContext()
			if pruned, err := st.PruneAlertEvents(workCtx, time.Now().UTC().Add(-alertEventRetention)); err != nil {
				logger.Warn("prune old alert events failed", "error", err)
			} else if pruned > 0 {
				logger.Info("pruned expired alert events", "count", pruned)
			}
			if backupEnabled {
				if err := mgr.RunDailyBackup(workCtx); err != nil {
					logger.Warn("daily sqlite backup failed", "error", err)
				}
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
