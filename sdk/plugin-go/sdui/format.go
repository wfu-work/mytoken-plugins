package sdui

import (
	"fmt"
	"math"
	"strings"
)

// FormatDurationMs formats a millisecond duration cleanly across ms -> s -> min -> h
// (e.g. "223ms", "1.07s", "15.88s", "1min 15s", "1h 30min"), matching host Meso UI formatting.
func FormatDurationMs(ms float64) string {
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms <= 0 {
		return "0ms"
	}
	if ms < 1 {
		s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", ms), "0"), ".")
		if s == "0" || s == "" {
			return "<1ms"
		}
		return s + "ms"
	}
	if rounded := math.Round(ms); rounded < 1000 {
		return fmt.Sprintf("%.0fms", rounded)
	}
	sec := ms / 1000.0
	if sec < 59.995 {
		s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", sec), "0"), ".")
		return s + "s"
	}
	totalSec := int64(math.Round(sec))
	if totalSec < 3600 {
		mins := totalSec / 60
		remSec := totalSec % 60
		if remSec == 0 {
			return fmt.Sprintf("%dmin", mins)
		}
		return fmt.Sprintf("%dmin %ds", mins, remSec)
	}
	hours := totalSec / 3600
	remMin := (totalSec % 3600) / 60
	remSec := totalSec % 60
	if remMin > 0 {
		return fmt.Sprintf("%dh %dmin", hours, remMin)
	}
	if remSec > 0 {
		return fmt.Sprintf("%dh %ds", hours, remSec)
	}
	return fmt.Sprintf("%dh", hours)
}

// FormatDurationIntMs formats an integer millisecond duration across ms -> s -> min -> h.
func FormatDurationIntMs(ms int64) string {
	return FormatDurationMs(float64(ms))
}
