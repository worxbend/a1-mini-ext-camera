package camera

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
)

const defaultThermalZonePath = "/sys/class/thermal/thermal_zone0/temp"

// DependencyStatus describes the availability of a runtime dependency on the Pi edge host.
type DependencyStatus struct {
	Name     string
	Target   string // binary name/path or sysfs path checked
	Required bool
	Found    bool
	Path     string
	Hint     string
}

// DependencyReport summarizes startup runtime checks without opening CSI hardware.
type DependencyReport struct {
	Items []DependencyStatus
}

// AllRequiredFound reports whether all required streaming/capture binaries were located.
func (r DependencyReport) AllRequiredFound() bool {
	for _, item := range r.Items {
		if item.Required && !item.Found {
			return false
		}
	}
	return true
}

// Log emits resolved dependency paths at Info level and actionable Warn messages for missing items.
func (r DependencyReport) Log(logger *slog.Logger) {
	if logger == nil {
		return
	}
	for _, item := range r.Items {
		if item.Found {
			logger.Info("edge dependency detected",
				"dependency", item.Name,
				"path", item.Path,
				"required", item.Required,
			)
		} else {
			logger.Warn("edge dependency missing",
				"dependency", item.Name,
				"target", item.Target,
				"required", item.Required,
				"hint", item.Hint,
			)
		}
	}
}

// Summary formats a human-readable diagnostic summary suitable for `-check-config` output.
func (r DependencyReport) Summary() string {
	var b strings.Builder
	b.WriteString("edge dependencies:\n")
	for _, item := range r.Items {
		kind := "optional"
		if item.Required {
			kind = "required"
		}
		if item.Found {
			fmt.Fprintf(&b, "  [ok]      %-14s (%s) -> %s\n", item.Name, kind, item.Path)
		} else {
			fmt.Fprintf(&b, "  [missing] %-14s (%s) target=%q: %s\n", item.Name, kind, item.Target, item.Hint)
		}
	}
	return b.String()
}

// CheckDependencies inspects runtime binaries (rpicam-vid, rpicam-still, ffmpeg, vcgencmd, iwgetid)
// via exec.LookPath and checks thermal sysfs via os.Stat without opening CSI camera hardware.
func CheckDependencies(rpicamVidBin, rpicamStillBin, ffmpegBin string) DependencyReport {
	return checkDependencies(
		rpicamVidBin,
		rpicamStillBin,
		ffmpegBin,
		exec.LookPath,
		os.Stat,
		defaultThermalZonePath,
	)
}

func checkDependencies(
	rpicamVidBin, rpicamStillBin, ffmpegBin string,
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	thermalPath string,
) DependencyReport {
	if strings.TrimSpace(rpicamVidBin) == "" {
		rpicamVidBin = "rpicam-vid"
	}
	if strings.TrimSpace(rpicamStillBin) == "" {
		rpicamStillBin = "rpicam-still"
	}
	if strings.TrimSpace(ffmpegBin) == "" {
		ffmpegBin = "ffmpeg"
	}

	specs := []struct {
		name     string
		target   string
		required bool
		hint     string
	}{
		{
			name:     "rpicam-vid",
			target:   rpicamVidBin,
			required: true,
			hint:     "install rpicam-apps (e.g. sudo apt install rpicam-apps-lite) or set camera.rpicam_vid_bin",
		},
		{
			name:     "rpicam-still",
			target:   rpicamStillBin,
			required: true,
			hint:     "install rpicam-apps (e.g. sudo apt install rpicam-apps-lite) or set camera.rpicam_still_bin",
		},
		{
			name:     "ffmpeg",
			target:   ffmpegBin,
			required: true,
			hint:     "install ffmpeg (e.g. sudo apt install ffmpeg) or set camera.ffmpeg_bin",
		},
		{
			name:     "vcgencmd",
			target:   "vcgencmd",
			required: false,
			hint:     "optional Pi throttling telemetry unavailable; install raspi-utils or libraspberrypi-bin",
		},
		{
			name:     "iwgetid",
			target:   "iwgetid",
			required: false,
			hint:     "optional Wi-Fi SSID telemetry unavailable; install wireless-tools",
		},
	}

	items := make([]DependencyStatus, 0, len(specs)+1)
	for _, sp := range specs {
		resolved, err := lookPath(sp.target)
		items = append(items, DependencyStatus{
			Name:     sp.name,
			Target:   sp.target,
			Required: sp.required,
			Found:    err == nil && resolved != "",
			Path:     resolved,
			Hint:     sp.hint,
		})
	}

	thermalFound := false
	if _, err := stat(thermalPath); err == nil {
		thermalFound = true
	}
	items = append(items, DependencyStatus{
		Name:     "thermal_zone0",
		Target:   thermalPath,
		Required: false,
		Found:    thermalFound,
		Path:     func() string {
			if thermalFound {
				return thermalPath
			}
			return ""
		}(),
		Hint: "Linux thermal sysfs unavailable; CPU temperature guardrail will be inactive",
	})

	return DependencyReport{Items: items}
}
