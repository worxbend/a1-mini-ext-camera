package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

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

	if *checkConfig {
		fmt.Printf("config ok (%s)\n", *cfgPath)
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sample := telemetry.CollectLinux()
	logger.Info("starting a1cam-edge",
		"version", version,
		"arch", runtime.GOARCH,
		"backend_url", cfg.Backend.URL,
		"default_preset", cfg.Camera.DefaultPreset,
		"printer_mqtt_enabled", cfg.Printer.Enabled,
		"cpu_temp_c", sample.CPUTempC,
		"mem_total_mb", sample.MemTotalMB,
	)

	if err := systemd.Ready(); err != nil {
		logger.Warn("systemd READY notification failed", "error", err)
	}

	var watchdogCh <-chan time.Time
	if wdInterval := systemd.WatchdogInterval(); wdInterval > 0 {
		wdTicker := time.NewTicker(wdInterval)
		defer wdTicker.Stop()
		watchdogCh = wdTicker.C
		logger.Info("systemd watchdog enabled", "ping_interval", wdInterval.String())
	}

	ticker := time.NewTicker(time.Duration(cfg.Telemetry.IntervalSec) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_ = systemd.Stopping()
			logger.Info("shutting down a1cam-edge")
			return
		case <-watchdogCh:
			if err := systemd.Watchdog(); err != nil {
				logger.Warn("systemd WATCHDOG ping failed", "error", err)
			}
		case <-ticker.C:
			m := telemetry.CollectLinux()
			logger.Debug("telemetry sample",
				"cpu_temp_c", m.CPUTempC,
				"load_1m", m.Load1m,
				"mem_used_mb", m.MemUsedMB,
			)
		}
	}
}
