package main

import (
	"math"

	"navi-desktop/service/player"
)

// Rules for the built-in player's resume point and watch history, kept free of
// mpv so they can be tested on any platform.

const (
	// builtinResumeLimit matches the PotPlayer flow: past 90% a film starts over.
	builtinResumeLimit = 0.90
	// builtinNaturalEndMin is how much uninterrupted playback must lead up to
	// the end before it counts as watched; dragging onto the last frame doesn't.
	builtinNaturalEndMin = 20.0
	// builtinSaveInterval is how often (seconds) a playing film's position is saved.
	builtinSaveInterval = 15.0
)

// builtinResumePosition returns where playback should start, in seconds.
func builtinResumePosition(history player.History) float64 {
	position, duration := history.Position.Seconds(), history.Duration.Seconds()
	if position <= 0 || duration <= 0 || position/duration >= builtinResumeLimit {
		return 0
	}
	return position
}

// builtinNaturalEnd reports whether reaching the end counts as watched: the
// last jump (or the start point) must be far enough before the end.
func builtinNaturalEnd(duration, lastJumpTarget float64) bool {
	return duration > 0 && duration-lastJumpTarget >= builtinNaturalEndMin
}

// builtinProgressState is what the progress saver last wrote.
type builtinProgressState struct {
	savedPosition float64
	savedAt       float64 // seconds on a monotonic clock
	paused        bool
}

// builtinShouldSave decides whether the current sample is worth writing:
// periodically while playing, and immediately when pause state flips.
func builtinShouldSave(last builtinProgressState, position float64, paused bool, now float64) bool {
	if math.Abs(position-last.savedPosition) < 1 {
		return false
	}
	return paused != last.paused || now-last.savedAt >= builtinSaveInterval
}
