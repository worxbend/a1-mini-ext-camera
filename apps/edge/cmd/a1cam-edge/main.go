package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/agent"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/bambu"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/camera"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/systemd"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/telemetry"
)

var version = "0.0.0-dev"

func main() {
	cfgPath := flag.String("config", "/etc/a1cam/edge.yaml", "path to edge YAML config")
	checkConfig := flag.Bool("check-config", false, "validate config and exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("a1cam-edge %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return
	}

	cfg, err := config.LoadFile(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	deps := camera.CheckDependencies(
		cfg.Camera.RpicamVidBin,
		cfg.Camera.RpicamStill,
		cfg.Camera.FFmpegBin,
	)

	if *checkConfig {
		fmt.Printf("config ok (%s)\n", *cfgPath)
		fmt.Print(deps.Summary())
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	deps.Log(logger)

	sample := telemetry.CollectLinuxContext(ctx)
	logger.Info("starting a1cam-edge",
		"version", version,
		"arch", runtime.GOARCH,
		"backend_url", cfg.Backend.URL,
		"default_preset", cfg.Camera.DefaultPreset,
		"printer_mqtt_enabled", cfg.Printer.Enabled,
		"cpu_temp_c", sample.CPUTempC,
		"mem_total_mb", sample.MemTotalMB,
	)

	camSup := camera.NewSupervisor(
		cfg.Camera.RpicamVidBin,
		cfg.Camera.RpicamStill,
		cfg.Camera.FFmpegBin,
		logger,
	)
	edgeAgent := agent.New(version, cfg, camSup, logger)

	var bgWG sync.WaitGroup

	// Signal systemd STOPPING=1 as soon as shutdown is requested (before stream/MQTT teardown).
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		<-ctx.Done()
		if err := systemd.Stopping(); err != nil {
			logger.Warn("systemd STOPPING notification failed", "error", err)
		}
	}()

	if cfg.Printer.Enabled {
		printerClient := bambu.NewClient(cfg.Printer, logger, edgeAgent.SendPrinterState)
		edgeAgent.SetPrinterSnapshot(printerClient.Snapshot)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			printerClient.Run(ctx)
		}()
	}

	if err := systemd.Ready(); err != nil {
		logger.Warn("systemd READY notification failed", "error", err)
	}

	if wdInterval := systemd.WatchdogInterval(); wdInterval > 0 {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			wdTicker := time.NewTicker(wdInterval)
			defer wdTicker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-wdTicker.C:
					if err := edgeAgent.CheckLiveness(); err != nil {
						logger.Warn("withholding systemd WATCHDOG ping: daemon liveness check failed", "error", err)
						continue
					}
					if err := systemd.Watchdog(); err != nil {
						logger.Warn("systemd WATCHDOG ping failed", "error", err)
					}
				}
			}
		}()
		logger.Info("systemd watchdog enabled", "ping_interval", wdInterval.String())
	}

	edgeAgent.Run(ctx)
	cancel()
	bgWG.Wait()
	logger.Info("a1cam-edge stopped cleanly")
}
