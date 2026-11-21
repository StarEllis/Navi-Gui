//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"navi-desktop/config"
	"navi-desktop/service/mpv"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows"
)

func builtinPlayerDLLPath() string { return config.DataPath("mpv", "libmpv-2.dll") }

func builtinPlayerAvailable() bool {
	_, err := os.Stat(builtinPlayerDLLPath())
	return err == nil
}

// builtinProgressFunc persists a position (seconds) for a film; completed marks
// it watched. It is called from the player's own goroutines.
type builtinProgressFunc func(mediaID string, position, duration float64, completed bool, paused bool)

// builtinPlayer drives one reusable libmpv instance whose video window sits
// underneath the (temporarily transparent) WebView, so Navi's own HTML
// controls are drawn on top of the picture.
type builtinPlayer struct {
	ctx    context.Context
	client *mpv.Client
	host   windows.HWND
	save   builtinProgressFunc
	clock  time.Time

	mu          sync.Mutex
	active      bool
	session     uint64
	filePath    string
	mediaID     string
	title       string
	loaded      bool
	errMsg      string
	openedAt    time.Time
	openPending bool
	openMs      float64

	// Watch history: lastJump is where playback last restarted from (open
	// position or a seek target); dragging suppresses saving temporary frames.
	dragging      bool
	lastJump      float64
	progress      builtinProgressState
	completedSent bool

	// Seek gate: at most one seek is handed to mpv at a time; while it runs,
	// newer requests overwrite pending so only the latest target survives.
	inflight    bool
	issuedAt    time.Time
	issuedExact bool
	issueGen    uint64
	pending     *builtinSeek

	keyframeMs []float64
	exactMs    []float64
}

type builtinSeek struct {
	position float64
	exact    bool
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

const seekWatchdog = 1500 * time.Millisecond

// builtinSettableProperties are the mpv properties the overlay may change.
var builtinSettableProperties = map[string]bool{
	"pause": true, "volume": true, "mute": true, "speed": true,
	"aid": true, "sid": true, "sub-margin-y": true,
}

func newBuiltinPlayer(ctx context.Context, save builtinProgressFunc) (*builtinPlayer, error) {
	dllPath := builtinPlayerDLLPath()
	if _, err := os.Stat(dllPath); err != nil {
		return nil, fmt.Errorf("找不到播放核心 %s", dllPath)
	}
	parent, err := findMainWindow()
	if err != nil {
		return nil, err
	}
	host, err := createVideoHost(parent)
	if err != nil {
		return nil, err
	}
	client, err := mpv.New(dllPath)
	if err != nil {
		return nil, err
	}
	options := [][2]string{
		{"wid", strconv.FormatUint(uint64(host), 10)},
		{"hwdec", "auto-safe"},
		{"keep-open", "always"},
		{"idle", "yes"},
		{"force-window", "no"},
		{"input-default-bindings", "no"},
		{"input-vo-keyboard", "no"},
		{"input-cursor", "no"},
		{"cursor-autohide", "no"},
		{"osd-level", "0"},
		{"cache", "yes"},
		{"demuxer-max-bytes", "256MiB"},
		{"demuxer-max-back-bytes", "256MiB"},
		{"sub-auto", "fuzzy"},
		{"slang", "chs,sc,zh-Hans,zh-CN,chi,zho,zh"},
		{"log-file", config.DataPath("logs", "mpv.log")},
	}
	for _, option := range options {
		if err := client.SetOption(option[0], option[1]); err != nil {
			client.Destroy()
			return nil, err
		}
	}
	if err := client.Initialize(); err != nil {
		client.Destroy()
		return nil, err
	}
	p := &builtinPlayer{ctx: ctx, client: client, host: host, save: save, clock: time.Now()}
	go p.eventLoop()
	go p.progressLoop()
	return p, nil
}

// Open plays a file from start (seconds) in the shared mpv core, replacing
// whatever was playing. It returns the new session number.
func (p *builtinPlayer) Open(mediaID, title, filePath string, start float64) (uint64, error) {
	p.flushProgress()
	p.mu.Lock()
	p.active = true
	p.session++
	session := p.session
	p.mediaID, p.title, p.filePath = mediaID, title, filePath
	p.loaded, p.errMsg = false, ""
	p.openedAt, p.openPending, p.openMs = time.Now(), true, 0
	p.dragging, p.lastJump, p.completedSent = false, start, false
	p.progress = builtinProgressState{savedPosition: start, savedAt: p.now()}
	p.inflight, p.pending = false, nil
	p.keyframeMs, p.exactMs = nil, nil
	p.mu.Unlock()

	// Transparent WebView lets the video window underneath show through.
	wailsruntime.WindowSetBackgroundColour(p.ctx, 10, 14, 23, 0)
	showVideoHost(p.host, true)
	if err := p.client.SetProperty("pause", "no"); err != nil {
		return 0, err
	}
	startOption := "start=" + strconv.FormatFloat(start, 'f', 3, 64)
	return session, p.client.CommandAsync("loadfile", filePath, "replace", "-1", startOption)
}

// ShowError puts the player into an error state for a film that can't be
// opened, keeping the overlay (and its next/previous buttons) usable.
func (p *builtinPlayer) ShowError(mediaID, title, filePath, message string) uint64 {
	p.flushProgress()
	_ = p.client.CommandAsync("stop")
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active = true
	p.session++
	p.mediaID, p.title, p.filePath = mediaID, title, filePath
	p.loaded, p.errMsg = false, message
	p.openPending, p.inflight, p.pending = false, false, nil
	return p.session
}

func (p *builtinPlayer) Close() {
	p.flushProgress()
	p.mu.Lock()
	wasActive := p.active
	p.active, p.pending, p.inflight, p.loaded = false, nil, false, false
	summary := p.statsLocked()
	p.mu.Unlock()
	// stop releases the file handle so the file can be moved or deleted.
	_ = p.client.CommandAsync("stop")
	showVideoHost(p.host, false)
	wailsruntime.WindowSetBackgroundColour(p.ctx, 10, 14, 23, 255)
	if wasActive {
		appendBuiltinPlayerLog("CLOSE media=%s open=%.0fms keyframe(n=%d median=%.0fms p90=%.0fms) exact(n=%d within1s=%d max=%.0fms)",
			summary.MediaID, summary.OpenMs, summary.KeyframeSeeks, summary.KeyframeMedianMs, summary.KeyframeP90Ms,
			summary.ExactSeeks, summary.ExactWithin1s, summary.ExactMaxMs)
	}
}

// Set changes one of builtinSettableProperties.
func (p *builtinPlayer) Set(name, value string) error {
	if !builtinSettableProperties[name] {
		return fmt.Errorf("unsupported player property %q", name)
	}
	return p.client.SetProperty(name, value)
}

// SetDragging marks a progress-bar drag; positions seen meanwhile are not saved.
func (p *builtinPlayer) SetDragging(dragging bool) {
	p.mu.Lock()
	p.dragging = dragging
	p.mu.Unlock()
}

// Seek queues a seek. Keyframe seeks are for live dragging; exact seeks land on
// the precise frame (release, click, or holding still while pressed).
func (p *builtinPlayer) Seek(position float64, exact bool) error {
	if position < 0 {
		position = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		return errors.New("player is not open")
	}
	p.lastJump = position
	p.pending = &builtinSeek{position: position, exact: exact}
	if !p.inflight {
		return p.issueLocked()
	}
	return nil
}

func (p *builtinPlayer) issueLocked() error {
	req := p.pending
	p.pending = nil
	if req == nil {
		return nil
	}
	flags := "absolute+keyframes"
	if req.exact {
		flags = "absolute+exact"
	}
	p.inflight, p.issuedAt, p.issuedExact = true, time.Now(), req.exact
	p.issueGen++
	gen := p.issueGen
	time.AfterFunc(seekWatchdog, func() { p.seekWatchdog(gen) })
	return p.client.CommandAsync("seek", strconv.FormatFloat(req.position, 'f', 3, 64), flags)
}

// seekWatchdog unblocks the gate if mpv never reported the seek as finished.
func (p *builtinPlayer) seekWatchdog(gen uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inflight && p.issueGen == gen {
		p.inflight = false
		if p.pending != nil {
			_ = p.issueLocked()
		}
	}
}

func (p *builtinPlayer) onPlaybackRestart() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.openPending {
		p.openPending = false
		p.openMs = msSince(p.openedAt, now)
		appendBuiltinPlayerLog("OPEN media=%s first_frame=%.0fms", p.mediaID, p.openMs)
	}
	if !p.inflight {
		return
	}
	elapsed := msSince(p.issuedAt, now)
	if p.issuedExact {
		p.exactMs = append(p.exactMs, elapsed)
		appendBuiltinPlayerLog("EXACT media=%s %.0fms", p.mediaID, elapsed)
	} else {
		p.keyframeMs = append(p.keyframeMs, elapsed)
	}
	p.inflight = false
	if p.pending != nil {
		_ = p.issueLocked()
	}
}

func (p *builtinPlayer) eventLoop() {
	for {
		ev := p.client.WaitEvent(-1)
		switch ev.ID {
		case mpv.EventShutdown:
			return
		case mpv.EventFileLoaded:
			p.mu.Lock()
			p.loaded = true
			p.mu.Unlock()
		case mpv.EventPlaybackRestart:
			p.onPlaybackRestart()
		case mpv.EventEndFile:
			if ev.EndFileReason == mpv.EndFileReasonError {
				p.mu.Lock()
				p.errMsg = fmt.Sprintf("无法播放这个文件（mpv 错误码 %d）", ev.EndFileError)
				p.mu.Unlock()
			}
		}
	}
}

func (p *builtinPlayer) now() float64 { return time.Since(p.clock).Seconds() }

// progressLoop saves the position while playing and marks a film watched when
// it plays through to the end.
func (p *builtinPlayer) progressLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			p.sampleProgress(false)
		}
	}
}

func (p *builtinPlayer) flushProgress() { p.sampleProgress(true) }

func (p *builtinPlayer) sampleProgress(force bool) {
	p.mu.Lock()
	if !p.active || !p.loaded || p.errMsg != "" || (p.dragging && !force) || p.save == nil {
		p.mu.Unlock()
		return
	}
	mediaID, last, lastJump, completedSent := p.mediaID, p.progress, p.lastJump, p.completedSent
	p.mu.Unlock()

	position, err := p.client.GetDouble("time-pos")
	if err != nil {
		return
	}
	duration, _ := p.client.GetDouble("duration")
	paused, _ := p.client.GetFlag("pause")
	eof, _ := p.client.GetFlag("eof-reached")
	if duration <= 0 {
		return
	}
	completed := eof && !completedSent && builtinNaturalEnd(duration, lastJump)
	if !completed && !builtinShouldSave(last, position, paused, p.now()) && !(force && position != last.savedPosition) {
		return
	}

	p.mu.Lock()
	if p.mediaID != mediaID {
		p.mu.Unlock()
		return
	}
	p.progress = builtinProgressState{savedPosition: position, savedAt: p.now(), paused: paused}
	if completed {
		p.completedSent = true
	}
	p.mu.Unlock()
	p.save(mediaID, position, duration, completed, paused)
}

func (p *builtinPlayer) Tracks() []BuiltinPlayerTrack {
	count, _ := strconv.Atoi(p.client.GetString("track-list/count"))
	tracks := make([]BuiltinPlayerTrack, 0, count)
	for i := 0; i < count; i++ {
		prefix := "track-list/" + strconv.Itoa(i) + "/"
		kind := p.client.GetString(prefix + "type")
		if kind != "audio" && kind != "sub" {
			continue
		}
		id, _ := strconv.Atoi(p.client.GetString(prefix + "id"))
		tracks = append(tracks, BuiltinPlayerTrack{
			ID: id, Type: kind,
			Title:    p.client.GetString(prefix + "title"),
			Lang:     p.client.GetString(prefix + "lang"),
			Codec:    p.client.GetString(prefix + "codec"),
			External: p.client.GetString(prefix+"external") == "yes",
			Selected: p.client.GetString(prefix+"selected") == "yes",
		})
	}
	return tracks
}

// Position returns the current playback position of the open film.
func (p *builtinPlayer) Position() (string, string, float64) {
	p.mu.Lock()
	mediaID, filePath := p.mediaID, p.filePath
	p.mu.Unlock()
	position, _ := p.client.GetDouble("time-pos")
	return mediaID, filePath, position
}

func (p *builtinPlayer) Status() BuiltinPlayerStatus {
	p.mu.Lock()
	status := p.statsLocked()
	p.mu.Unlock()
	if status.Active && status.Loaded {
		status.Position, _ = p.client.GetDouble("time-pos")
		status.Duration, _ = p.client.GetDouble("duration")
		status.Paused, _ = p.client.GetFlag("pause")
		status.Volume, _ = p.client.GetDouble("volume")
		status.Muted, _ = p.client.GetFlag("mute")
		status.Speed, _ = p.client.GetDouble("speed")
	}
	return status
}

func (p *builtinPlayer) statsLocked() BuiltinPlayerStatus {
	s := BuiltinPlayerStatus{
		Active: p.active, Session: p.session, MediaID: p.mediaID, Title: p.title, Loaded: p.loaded, Error: p.errMsg,
		OpenMs: p.openMs, KeyframeSeeks: len(p.keyframeMs), ExactSeeks: len(p.exactMs),
	}
	if len(p.keyframeMs) > 0 {
		sorted := append([]float64(nil), p.keyframeMs...)
		sort.Float64s(sorted)
		s.KeyframeMedianMs = sorted[len(sorted)/2]
		s.KeyframeP90Ms = sorted[(len(sorted)*9)/10]
	}
	for _, ms := range p.exactMs {
		if ms <= 1000 {
			s.ExactWithin1s++
		}
		if ms > s.ExactMaxMs {
			s.ExactMaxMs = ms
		}
	}
	if n := len(p.exactMs); n > 0 {
		s.ExactLastMs = p.exactMs[n-1]
	}
	return s
}

func (p *builtinPlayer) Destroy() {
	p.flushProgress()
	p.client.Destroy()
}

func msSince(start, now time.Time) float64 {
	return float64(now.Sub(start).Microseconds()) / 1000
}

func appendBuiltinPlayerLog(format string, args ...interface{}) {
	file, err := os.OpenFile(config.DataPath("logs", "builtin_player.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = fmt.Fprintf(file, "%s %s\n", time.Now().Format(time.RFC3339Nano), fmt.Sprintf(format, args...))
}

// ---- video host window ----

// user32 and the window-class/message-loop procs are shared with tray_windows.go.
var (
	procSetWindowPos   = user32.NewProc("SetWindowPos")
	procShowWindow     = user32.NewProc("ShowWindow")
	procGetClientRect  = user32.NewProc("GetClientRect")
	procGetParent      = user32.NewProc("GetParent")
	procSetTimer       = user32.NewProc("SetTimer")
	procGetStockObject = windows.NewLazySystemDLL("gdi32.dll").NewProc("GetStockObject")
)

const (
	wsChild        = 0x40000000
	wsClipChildren = 0x02000000
	wsDisabled     = 0x08000000
	hwndBottom     = 1
	swpNoSize      = 0x0001
	swpNoMove      = 0x0002
	swpNoActivate  = 0x0010
	swpShowWindow  = 0x0040
	swHide         = 0
	wmTimer        = 0x0113
	blackBrush     = 4
)

type wndClassEx struct {
	size, style                   uint32
	wndProc                       uintptr
	clsExtra, wndExtra            int32
	instance, icon, cursor, brush windows.Handle
	menuName, className           *uint16
	iconSm                        windows.Handle
}

type winRect struct{ left, top, right, bottom int32 }

type winMsg struct {
	hwnd    windows.HWND
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

var hostWndProc = windows.NewCallback(func(hwnd windows.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == wmTimer {
		fitVideoHost(hwnd)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
})

// findMainWindow returns this process's Wails top-level window.
func findMainWindow() (windows.HWND, error) {
	pid := windows.GetCurrentProcessId()
	var found windows.HWND
	callback := windows.NewCallback(func(raw uintptr, _ uintptr) uintptr {
		handle := windows.HWND(raw)
		var owner uint32
		if _, err := windows.GetWindowThreadProcessId(handle, &owner); err != nil || owner != pid {
			return 1
		}
		buffer := make([]uint16, 64)
		n, err := windows.GetClassName(handle, &buffer[0], int32(len(buffer)))
		if err == nil && windows.UTF16ToString(buffer[:n]) == "wailsWindow" {
			found = handle
			return 0
		}
		return 1
	})
	_ = windows.EnumWindows(callback, nil)
	if found == 0 {
		return 0, errors.New("找不到 Navi 主窗口")
	}
	return found, nil
}

// createVideoHost creates a black child window at the bottom of the main
// window's z-order on a dedicated thread with its own message loop. A timer
// keeps it sized to the parent's client area (resize, maximize, fullscreen).
func createVideoHost(parent windows.HWND) (windows.HWND, error) {
	result := make(chan windows.HWND, 1)
	failure := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		className, _ := windows.UTF16PtrFromString("NaviVideoHost")
		brush, _, _ := procGetStockObject.Call(blackBrush)
		class := wndClassEx{wndProc: hostWndProc, brush: windows.Handle(brush), className: className}
		class.size = uint32(unsafe.Sizeof(class))
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
		var rect winRect
		procGetClientRect.Call(uintptr(parent), uintptr(unsafe.Pointer(&rect)))
		raw, _, callErr := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), 0,
			// No WS_CLIPSIBLINGS: the WebView covers the whole client area above
			// this window, and clipping against it would hide the video entirely.
			wsChild|wsClipChildren|wsDisabled,
			0, 0, uintptr(rect.right), uintptr(rect.bottom), uintptr(parent), 0, 0, 0)
		if raw == 0 {
			failure <- fmt.Errorf("create video host window: %v", callErr)
			return
		}
		hwnd := windows.HWND(raw)
		procSetTimer.Call(raw, 1, 100, 0)
		result <- hwnd
		var msg winMsg
		for {
			ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(ret) <= 0 {
				return
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}()
	select {
	case hwnd := <-result:
		return hwnd, nil
	case err := <-failure:
		return 0, err
	}
}

func fitVideoHost(hwnd windows.HWND) {
	parent, _, _ := procGetParent.Call(uintptr(hwnd))
	var rect winRect
	procGetClientRect.Call(parent, uintptr(unsafe.Pointer(&rect)))
	procSetWindowPos.Call(uintptr(hwnd), hwndBottom, 0, 0, uintptr(rect.right), uintptr(rect.bottom), swpNoActivate)
}

func showVideoHost(hwnd windows.HWND, visible bool) {
	if !visible {
		procShowWindow.Call(uintptr(hwnd), swHide)
		return
	}
	fitVideoHost(hwnd)
	procSetWindowPos.Call(uintptr(hwnd), hwndBottom, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate|swpShowWindow)
}
