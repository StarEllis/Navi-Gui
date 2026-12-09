package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"navi-desktop/service/player"
)

// eventPlayerOpenBuiltin asks the frontend to open the built-in player for a
// film. Every play entry (cards, detail, random, assistant) goes through
// playMedia, which emits this when built-in playback is in effect.
const eventPlayerOpenBuiltin = "player:open-builtin"

// builtinPlaybackEnabled: the built-in player is used unless the user turned
// on "use external player", provided the mpv core is installed.
func (a *App) builtinPlaybackEnabled() bool {
	settings, _ := a.GetDesktopSettings()
	if settings != nil && settings.UseExternalPlayer {
		return false
	}
	return builtinPlayerAvailable()
}

func (a *App) ensureBuiltinPlayer() (*builtinPlayer, error) {
	a.builtinPlayerMu.Lock()
	defer a.builtinPlayerMu.Unlock()
	if a.builtinPlayer != nil {
		return a.builtinPlayer, nil
	}
	p, err := newBuiltinPlayer(a.ctx, a.saveBuiltinProgress)
	if err != nil {
		return nil, err
	}
	a.builtinPlayer = p
	return p, nil
}

func (a *App) currentBuiltinPlayer() (*builtinPlayer, error) {
	a.builtinPlayerMu.Lock()
	defer a.builtinPlayerMu.Unlock()
	if a.builtinPlayer == nil {
		return nil, errors.New("player is not open")
	}
	return a.builtinPlayer, nil
}

// BuiltinPlayerOpenResult describes the film the player switched to.
type BuiltinPlayerOpenResult struct {
	Session uint64  `json:"session"`
	MediaID string  `json:"media_id"`
	Title   string  `json:"title"`
	Start   float64 `json:"start"`
	Error   string  `json:"error"`
}

// BuiltinPlayerStatus is polled by the player overlay.
type BuiltinPlayerStatus struct {
	Active           bool    `json:"active"`
	Session          uint64  `json:"session"`
	MediaID          string  `json:"media_id"`
	Title            string  `json:"title"`
	Loaded           bool    `json:"loaded"`
	Error            string  `json:"error"`
	Position         float64 `json:"position"`
	Duration         float64 `json:"duration"`
	Paused           bool    `json:"paused"`
	Volume           float64 `json:"volume"`
	Muted            bool    `json:"muted"`
	Speed            float64 `json:"speed"`
	OpenMs           float64 `json:"open_ms"`
	KeyframeSeeks    int     `json:"keyframe_seeks"`
	KeyframeMedianMs float64 `json:"keyframe_median_ms"`
	KeyframeP90Ms    float64 `json:"keyframe_p90_ms"`
	ExactSeeks       int     `json:"exact_seeks"`
	ExactWithin1s    int     `json:"exact_within_1s"`
	ExactLastMs      float64 `json:"exact_last_ms"`
	ExactMaxMs       float64 `json:"exact_max_ms"`
}

// BuiltinPlayerTrack is one audio or subtitle track of the current file.
type BuiltinPlayerTrack struct {
	ID       int    `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Lang     string `json:"lang"`
	Codec    string `json:"codec"`
	External bool   `json:"external"`
	Selected bool   `json:"selected"`
}

// BuiltinPlayerOpen plays a film inside Navi from its resume point. A film that
// can't be opened (offline drive, missing file) comes back with Error set so the
// player stays open and the user can move on to the next one.
func (a *App) BuiltinPlayerOpen(mediaID, filePath string) (BuiltinPlayerOpenResult, error) {
	p, err := a.ensureBuiltinPlayer()
	if err != nil {
		return BuiltinPlayerOpenResult{}, err
	}
	media, err := a.repos.Media.FindByID(strings.TrimSpace(mediaID))
	if err != nil {
		return BuiltinPlayerOpenResult{}, err
	}
	title := strings.TrimSpace(media.Title)
	if title == "" {
		title = filepath.Base(media.FilePath)
	}
	result := BuiltinPlayerOpenResult{MediaID: media.ID, Title: title}

	targetPath, err := a.resolvePlaybackPath(media, filePath)
	if err != nil {
		result.Error = err.Error()
		result.Session = p.ShowError(media.ID, title, targetPath, result.Error)
		return result, nil
	}

	history, err := player.NewGormHistoryStore(a.db, desktopUserID).Load(a.ctx, media.ID)
	if err != nil {
		return BuiltinPlayerOpenResult{}, err
	}
	result.Start = builtinResumePosition(history)
	result.Session, err = p.Open(media.ID, title, targetPath, result.Start)
	return result, err
}

// saveBuiltinProgress writes the player's position into the watch history and
// tells the library views, like the PotPlayer sync does.
func (a *App) saveBuiltinProgress(mediaID string, position, duration float64, completed bool, paused bool) {
	if a.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	history := player.History{
		MediaID:   mediaID,
		Position:  time.Duration(position * float64(time.Second)),
		Duration:  time.Duration(duration * float64(time.Second)),
		Completed: completed,
		UpdatedAt: time.Now(),
	}
	if err := player.NewGormHistoryStore(a.db, desktopUserID).Save(ctx, &history); err != nil {
		if a.logger != nil {
			a.logger.Warnf("save built-in playback progress failed: media=%s err=%v", mediaID, err)
		}
		return
	}
	state := player.StatePlaying
	if paused {
		state = player.StatePaused
	}
	playbackEventSink{app: a}.MediaStateUpdated(player.StateEvent{
		MediaID: mediaID, Position: position, Duration: duration,
		ProgressPercent: position / duration * 100, Completed: history.Completed,
		IsWatched: history.Completed, LastWatchedAt: history.UpdatedAt, PlaybackState: state,
	})
}

func (a *App) BuiltinPlayerSeek(position float64, exact bool) error {
	p, err := a.currentBuiltinPlayer()
	if err != nil {
		return err
	}
	return p.Seek(position, exact)
}

// BuiltinPlayerSet changes pause, volume, mute, speed, aid, sid or sub-margin-y.
func (a *App) BuiltinPlayerSet(name, value string) error {
	p, err := a.currentBuiltinPlayer()
	if err != nil {
		return err
	}
	return p.Set(name, value)
}

func (a *App) BuiltinPlayerSetDragging(dragging bool) {
	if p, err := a.currentBuiltinPlayer(); err == nil {
		p.SetDragging(dragging)
	}
}

func (a *App) BuiltinPlayerStatus() BuiltinPlayerStatus {
	p, err := a.currentBuiltinPlayer()
	if err != nil {
		return BuiltinPlayerStatus{}
	}
	return p.Status()
}

func (a *App) BuiltinPlayerTracks() []BuiltinPlayerTrack {
	p, err := a.currentBuiltinPlayer()
	if err != nil {
		return nil
	}
	return p.Tracks()
}

func (a *App) BuiltinPlayerClose() {
	if p, err := a.currentBuiltinPlayer(); err == nil {
		p.Close()
	}
}

// BuiltinPlayerOpenExternal closes the built-in player and continues the same
// film in the configured external player (PotPlayer resumes at the position).
func (a *App) BuiltinPlayerOpenExternal() error {
	p, err := a.currentBuiltinPlayer()
	if err != nil {
		return err
	}
	mediaID, filePath, position := p.Position()
	p.Close()
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return err
	}
	settings, _ := a.GetDesktopSettings()
	playerPath := preferredPlayerPath(settings, true)
	if isPotPlayerExecutable(playerPath) && a.playback != nil {
		err := a.playback.PlayAt(a.ctx, media.ID, filePath, playerPath, time.Duration(position*float64(time.Second)))
		var startedWarning *player.StartedWithoutSyncError
		if err == nil || errors.As(err, &startedWarning) {
			return nil
		}
		if !errors.Is(err, player.ErrUnsupported) {
			return err
		}
	}
	return startDetachedCommand(buildOpenFileCommand(filePath, playerPath))
}
