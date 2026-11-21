//go:build !windows

package main

import (
	"context"
	"errors"
)

type builtinPlayer struct{}

type builtinProgressFunc func(mediaID string, position, duration float64, completed bool, paused bool)

type BuiltinPlayerStatus struct {
	Active bool `json:"active"`
}

type BuiltinPlayerTrack struct {
	ID int `json:"id"`
}

func builtinPlayerAvailable() bool { return false }

func newBuiltinPlayer(context.Context, builtinProgressFunc) (*builtinPlayer, error) {
	return nil, errors.New("built-in player is only available on Windows")
}

func (*builtinPlayer) Open(string, string, string, float64) (uint64, error) { return 0, nil }
func (*builtinPlayer) ShowError(string, string, string, string) uint64      { return 0 }
func (*builtinPlayer) Close()                                               {}
func (*builtinPlayer) Set(string, string) error                             { return nil }
func (*builtinPlayer) SetDragging(bool)                                     {}
func (*builtinPlayer) Seek(float64, bool) error                             { return nil }
func (*builtinPlayer) Tracks() []BuiltinPlayerTrack                         { return nil }
func (*builtinPlayer) Position() (string, string, float64)                  { return "", "", 0 }
func (*builtinPlayer) Status() BuiltinPlayerStatus                          { return BuiltinPlayerStatus{} }
func (*builtinPlayer) Destroy()                                             {}
