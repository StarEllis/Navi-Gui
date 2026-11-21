//go:build windows

// mpv-seek-bench measures how fast the built-in player's mpv core opens a file,
// refreshes the picture while dragging (keyframe seeks) and lands precise jumps,
// using the same seek modes as the player overlay. No window is shown.
//
//	go run ./cmd/mpv-seek-bench -dll <libmpv-2.dll> <file> [file...]
package main

import (
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"navi-desktop/service/mpv"
)

func main() {
	dll := flag.String("dll", "", "path to libmpv-2.dll")
	flag.Parse()
	for _, file := range flag.Args() {
		if err := bench(*dll, file); err != nil {
			fmt.Printf("%s\n  ERROR %v\n", filepath.Base(file), err)
		}
	}
}

func bench(dll, file string) error {
	if _, err := os.Stat(file); err != nil {
		return err
	}
	c, err := mpv.New(dll)
	if err != nil {
		return err
	}
	defer c.Destroy()
	for _, o := range [][2]string{{"vo", "null"}, {"ao", "null"}, {"hwdec", "auto-copy-safe"}, {"pause", "yes"},
		{"keep-open", "always"}, {"cache", "yes"}, {"demuxer-max-bytes", "256MiB"}, {"demuxer-max-back-bytes", "256MiB"}} {
		if err := c.SetOption(o[0], o[1]); err != nil {
			return err
		}
	}
	if err := c.Initialize(); err != nil {
		return err
	}

	start := time.Now()
	if err := c.CommandAsync("loadfile", file); err != nil {
		return err
	}
	if err := waitRestart(c, 30*time.Second); err != nil {
		return fmt.Errorf("open: %w", err)
	}
	openMs := ms(time.Since(start))
	duration, _ := c.GetDouble("duration")

	// Simulated drag: sweep 5%→95% in 40 steps; each step waits for its frame.
	var drag []float64
	for i := 0; i < 40; i++ {
		pos := duration * (0.05 + 0.9*float64(i)/39)
		d, err := seek(c, pos, "absolute+keyframes")
		if err != nil {
			return fmt.Errorf("drag seek: %w", err)
		}
		drag = append(drag, d)
	}
	// Far precise jumps (release / click), random positions.
	rng := rand.New(rand.NewSource(1))
	var exact []float64
	within := 0
	for i := 0; i < 20; i++ {
		pos := duration * (0.02 + 0.96*rng.Float64())
		d, err := seek(c, pos, "absolute+exact")
		if err != nil {
			return fmt.Errorf("exact seek: %w", err)
		}
		exact = append(exact, d)
		if d <= 1000 {
			within++
		}
	}
	fmt.Printf("%s (%.0f min)\n  open %.0f ms | drag median %.0f / p90 %.0f ms | exact median %.0f / max %.0f ms, %d/20 within 1s\n",
		filepath.Base(file), duration/60, openMs, pct(drag, 50), pct(drag, 90), pct(exact, 50), pct(exact, 100), within)
	return nil
}

func seek(c *mpv.Client, pos float64, flags string) (float64, error) {
	start := time.Now()
	if err := c.CommandAsync("seek", strconv.FormatFloat(pos, 'f', 3, 64), flags); err != nil {
		return 0, err
	}
	if err := waitRestart(c, 15*time.Second); err != nil {
		return 0, err
	}
	return ms(time.Since(start)), nil
}

func waitRestart(c *mpv.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ev := c.WaitEvent(0.5)
		switch ev.ID {
		case mpv.EventPlaybackRestart:
			return nil
		case mpv.EventEndFile:
			if ev.EndFileReason == mpv.EndFileReasonError {
				return fmt.Errorf("mpv could not play the file (error %d)", ev.EndFileError)
			}
		}
	}
	return fmt.Errorf("timed out after %s", timeout)
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func pct(values []float64, p int) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	i := (len(sorted) - 1) * p / 100
	return sorted[i]
}
