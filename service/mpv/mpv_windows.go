//go:build windows

// Package mpv is a minimal libmpv client loaded from libmpv-2.dll at runtime,
// so the build stays cgo-free.
package mpv

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	formatFlag   = 3
	formatDouble = 5
)

// Event IDs used by callers (see mpv/client.h).
const (
	EventShutdown        = 1
	EventEndFile         = 7
	EventFileLoaded      = 8
	EventPlaybackRestart = 21
)

// EndFileReasonError is mpv_end_file_reason MPV_END_FILE_REASON_ERROR.
const EndFileReasonError = 4

type procs struct {
	create, initialize, setOptionString, commandAsync, getProperty, getPropertyString,
	setPropertyString, waitEvent, wakeup, terminateDestroy, errorString, free *windows.LazyProc
}

var (
	loadMu sync.Mutex
	loaded *procs
)

func load(dllPath string) (*procs, error) {
	loadMu.Lock()
	defer loadMu.Unlock()
	if loaded != nil {
		return loaded, nil
	}
	dll := windows.NewLazyDLL(dllPath)
	if err := dll.Load(); err != nil {
		return nil, fmt.Errorf("load %s: %w", dllPath, err)
	}
	p := &procs{
		create:            dll.NewProc("mpv_create"),
		initialize:        dll.NewProc("mpv_initialize"),
		setOptionString:   dll.NewProc("mpv_set_option_string"),
		commandAsync:      dll.NewProc("mpv_command_async"),
		getProperty:       dll.NewProc("mpv_get_property"),
		getPropertyString: dll.NewProc("mpv_get_property_string"),
		free:              dll.NewProc("mpv_free"),
		setPropertyString: dll.NewProc("mpv_set_property_string"),
		waitEvent:         dll.NewProc("mpv_wait_event"),
		wakeup:            dll.NewProc("mpv_wakeup"),
		terminateDestroy:  dll.NewProc("mpv_terminate_destroy"),
		errorString:       dll.NewProc("mpv_error_string"),
	}
	loaded = p
	return p, nil
}

// Client wraps one mpv_handle. All methods are safe for concurrent use
// (the libmpv client API is thread-safe).
type Client struct {
	p      *procs
	handle uintptr
}

// Event is the subset of mpv_event the player needs.
type Event struct {
	ID            int32
	Error         int32
	EndFileReason int32
	EndFileError  int32
}

// New creates an uninitialized mpv instance. Set options, then call Initialize.
func New(dllPath string) (*Client, error) {
	p, err := load(dllPath)
	if err != nil {
		return nil, err
	}
	h, _, _ := p.create.Call()
	if h == 0 {
		return nil, errors.New("mpv_create failed")
	}
	return &Client{p: p, handle: h}, nil
}

func (c *Client) check(code uintptr, what string) error {
	rc := int32(code)
	if rc >= 0 {
		return nil
	}
	msg, _, _ := c.p.errorString.Call(uintptr(rc))
	return fmt.Errorf("mpv %s: %s", what, windows.BytePtrToString((*byte)(unsafe.Pointer(msg))))
}

func cstr(s string) *byte {
	b, _ := windows.BytePtrFromString(s)
	return b
}

func (c *Client) SetOption(name, value string) error {
	n, v := cstr(name), cstr(value)
	rc, _, _ := c.p.setOptionString.Call(c.handle, uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(v)))
	runtime.KeepAlive(n)
	runtime.KeepAlive(v)
	return c.check(rc, "set option "+name)
}

func (c *Client) Initialize() error {
	rc, _, _ := c.p.initialize.Call(c.handle)
	return c.check(rc, "initialize")
}

// CommandAsync queues a command and returns without waiting for the core.
func (c *Client) CommandAsync(args ...string) error {
	ptrs := make([]*byte, len(args)+1)
	for i, a := range args {
		ptrs[i] = cstr(a)
	}
	rc, _, _ := c.p.commandAsync.Call(c.handle, 0, uintptr(unsafe.Pointer(&ptrs[0])))
	runtime.KeepAlive(ptrs)
	return c.check(rc, "command "+args[0])
}

func (c *Client) SetProperty(name, value string) error {
	n, v := cstr(name), cstr(value)
	rc, _, _ := c.p.setPropertyString.Call(c.handle, uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(v)))
	runtime.KeepAlive(n)
	runtime.KeepAlive(v)
	return c.check(rc, "set property "+name)
}

func (c *Client) GetDouble(name string) (float64, error) {
	n := cstr(name)
	var out float64
	rc, _, _ := c.p.getProperty.Call(c.handle, uintptr(unsafe.Pointer(n)), formatDouble, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(n)
	return out, c.check(rc, "get "+name)
}

func (c *Client) GetFlag(name string) (bool, error) {
	n := cstr(name)
	var out int32
	rc, _, _ := c.p.getProperty.Call(c.handle, uintptr(unsafe.Pointer(n)), formatFlag, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(n)
	return out != 0, c.check(rc, "get "+name)
}

// GetString returns a property as text ("" when unavailable).
func (c *Client) GetString(name string) string {
	n := cstr(name)
	raw, _, _ := c.p.getPropertyString.Call(c.handle, uintptr(unsafe.Pointer(n)))
	runtime.KeepAlive(n)
	if raw == 0 {
		return ""
	}
	value := windows.BytePtrToString((*byte)(unsafe.Pointer(raw)))
	c.p.free.Call(raw)
	return value
}

// mpvEvent mirrors struct mpv_event on 64-bit Windows.
type mpvEvent struct {
	id            int32
	err           int32
	replyUserdata uint64
	data          uintptr
}

// mpvEventEndFile mirrors the leading fields of struct mpv_event_end_file.
type mpvEventEndFile struct {
	reason int32
	err    int32
}

// WaitEvent blocks up to timeout seconds (negative waits forever).
func (c *Client) WaitEvent(timeout float64) Event {
	// Windows x64 passes doubles in XMM registers; Go's syscall trampoline
	// mirrors the integer argument registers into XMM0-3, so the bit pattern works.
	raw, _, _ := c.p.waitEvent.Call(c.handle, uintptr(math.Float64bits(timeout)))
	ev := (*mpvEvent)(unsafe.Pointer(raw))
	out := Event{ID: ev.id, Error: ev.err}
	if ev.id == EventEndFile && ev.data != 0 {
		ef := (*mpvEventEndFile)(unsafe.Pointer(ev.data))
		out.EndFileReason, out.EndFileError = ef.reason, ef.err
	}
	return out
}

func (c *Client) Wakeup() { c.p.wakeup.Call(c.handle) }

// Destroy stops playback and frees the instance; the handle is unusable afterwards.
func (c *Client) Destroy() { c.p.terminateDestroy.Call(c.handle) }
