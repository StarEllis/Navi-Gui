import React, { useCallback, useEffect, useRef, useState, useSyncExternalStore } from 'react';
import { createPortal } from 'react-dom';
import {
    Check,
    ChevronLeft,
    ExternalLink,
    Maximize,
    Minimize,
    Pause,
    Play,
    SkipBack,
    SkipForward,
    Subtitles,
    Volume2,
    VolumeX,
} from 'lucide-react';
import {
    BuiltinPlayerClose,
    BuiltinPlayerOpen,
    BuiltinPlayerOpenExternal,
    BuiltinPlayerSeek,
    BuiltinPlayerSet,
    BuiltinPlayerSetDragging,
    BuiltinPlayerStatus,
    BuiltinPlayerTracks,
    GetMediaDetail,
} from '../../wailsjs/go/main/App';
import type { main } from '../../wailsjs/go/models';
import { WindowFullscreen, WindowToggleMaximise, WindowUnfullscreen } from '../../wailsjs/runtime/runtime';
import { formatPlaybackTime } from '../utils/mediaPlaybackState';
import { formatError, formatMediaMeta, toLocalAssetUrl } from '../utils/media';
import { closePlayer, getPlayerState, setPlayerMedia, subscribePlayer } from '../utils/playerStore';
import './InlinePlayer.css';

// The built-in player: mpv draws the video in a native window underneath the
// transparent WebView; this overlay only draws the controls on top.

const HOLD_REFINE_MS = 180;
const SETTLE_TIMEOUT_MS = 2500;
const CONTROLS_HIDE_MS = 2500;
const SPEEDS = [0.5, 0.75, 1, 1.25, 1.5, 2];
// mpv subtitle margin (in 720p-scaled pixels): lift subtitles above the controls.
const SUB_MARGIN_WITH_CONTROLS = 90;
const SUB_MARGIN_DEFAULT = 34;
const VOLUME_STORAGE_KEY = 'navi.desktop.playerVolume.v1';

const loadVolume = () => {
    try {
        const saved = JSON.parse(window.localStorage.getItem(VOLUME_STORAGE_KEY) || 'null');
        if (saved && typeof saved.volume === 'number') {
            return { volume: Math.min(100, Math.max(0, saved.volume)), muted: saved.muted === true };
        }
    } catch (_error) {
        // fall through to the default
    }
    return { volume: 100, muted: false };
};

const persistVolume = (volume: number, muted: boolean) => {
    try {
        window.localStorage.setItem(VOLUME_STORAGE_KEY, JSON.stringify({ volume, muted }));
    } catch (_error) {
        // a lost preference is harmless
    }
};

const trackLabel = (track: main.BuiltinPlayerTrack) => {
    const parts = [track.title, track.lang, track.codec].filter((part) => part && part.trim());
    const label = parts.length > 0 ? parts.join(' · ') : `轨道 ${track.id}`;
    return track.external ? `${label}（外挂）` : label;
};

const InlinePlayer: React.FC = () => {
    const player = useSyncExternalStore(subscribePlayer, getPlayerState);
    const { mediaId, queue, selectedFile } = player;
    const filePath = selectedFile?.mediaId === mediaId ? selectedFile.path : '';
    const index = queue.indexOf(mediaId);
    const prevId = index > 0 ? queue[index - 1] : '';
    const nextId = index >= 0 && index < queue.length - 1 ? queue[index + 1] : '';

    const [openInfo, setOpenInfo] = useState<main.BuiltinPlayerOpenResult | null>(null);
    const [openError, setOpenError] = useState('');
    const [status, setStatus] = useState<main.BuiltinPlayerStatus | null>(null);
    const [tracks, setTracks] = useState<main.BuiltinPlayerTrack[]>([]);
    const [dragPos, setDragPos] = useState<number | null>(null);
    const [hover, setHover] = useState<{ x: number; pos: number } | null>(null);
    const [fullscreen, setFullscreen] = useState(false);
    const [controlsVisible, setControlsVisible] = useState(true);
    const [settingsOpen, setSettingsOpen] = useState(false);
    const [showStats, setShowStats] = useState(false);
    const [volume, setVolume] = useState(() => loadVolume());
    const [media, setMedia] = useState<any>(null);
    const [nextMedia, setNextMedia] = useState<any>(null);
    const [nextCardVisible, setNextCardVisible] = useState(false);

    const barRef = useRef<HTMLDivElement>(null);
    const drag = useRef({ active: false, wasPaused: false, target: 0, startPos: 0, holdTimer: 0, settleUntil: 0 });
    const dragPosRef = useRef<number | null>(null);
    const statusRef = useRef<main.BuiltinPlayerStatus | null>(null);
    const sessionRef = useRef(0);
    const fullscreenRef = useRef(false);
    const volumeRef = useRef(volume);
    const hideTimerRef = useRef(0);
    const clickTimerRef = useRef(0);
    const tracksSessionRef = useRef(0);
    const openChainRef = useRef<Promise<void>>(Promise.resolve());

    const showDragPos = (value: number | null) => {
        dragPosRef.current = value;
        setDragPos(value);
    };

    // Open (or switch to) the current film.
    useEffect(() => {
        let cancelled = false;
        setOpenInfo(null);
        setOpenError('');
        setStatus(null);
        setTracks([]);
        setSettingsOpen(false);
        showDragPos(null);
        statusRef.current = null;
        sessionRef.current = 0;
        // Opens run one after another so quick PageDown presses reach mpv in
        // order and the last film asked for is the one that plays.
        const opening = openChainRef.current.then(() => (cancelled ? null : BuiltinPlayerOpen(mediaId, filePath)));
        openChainRef.current = opening.then(() => undefined, () => undefined);
        opening
            .then((result) => {
                if (!result || cancelled) {
                    return;
                }
                sessionRef.current = result.session;
                setOpenInfo(result);
                const { volume: level, muted } = volumeRef.current;
                void BuiltinPlayerSet('volume', String(level));
                void BuiltinPlayerSet('mute', muted ? 'yes' : 'no');
            })
            .catch((error) => {
                if (!cancelled) {
                    setOpenError(formatError(error));
                }
            });
        return () => {
            cancelled = true;
        };
    }, [mediaId, filePath, player.openVersion]);

    // The film's own details for the meta line under the title.
    useEffect(() => {
        let cancelled = false;
        setMedia(null);
        GetMediaDetail(mediaId)
            .then((detail) => {
                if (!cancelled) {
                    setMedia(detail);
                }
            })
            .catch((error) => console.error(error));
        return () => {
            cancelled = true;
        };
    }, [mediaId]);

    // The next film's card is fetched the first time it is shown.
    useEffect(() => {
        setNextMedia(null);
    }, [nextId]);

    useEffect(() => {
        if (!nextCardVisible || !nextId || nextMedia?.id === nextId) {
            return;
        }
        let cancelled = false;
        GetMediaDetail(nextId)
            .then((detail) => {
                if (!cancelled) {
                    setNextMedia(detail);
                }
            })
            .catch(() => undefined);
        return () => {
            cancelled = true;
        };
    }, [nextCardVisible, nextId, nextMedia?.id]);

    // Close the core when the overlay goes away.
    useEffect(() => {
        document.documentElement.classList.add('inline-player-open');
        return () => {
            document.documentElement.classList.remove('inline-player-open');
            if (fullscreenRef.current) {
                WindowUnfullscreen();
            }
            void BuiltinPlayerClose();
        };
    }, []);

    useEffect(() => {
        const timer = window.setInterval(async () => {
            const next = await BuiltinPlayerStatus();
            // Ignore samples from a film we already switched away from.
            if (!sessionRef.current || next.session !== sessionRef.current) {
                return;
            }
            statusRef.current = next;
            setStatus(next);
            if (next.loaded && tracksSessionRef.current !== next.session) {
                tracksSessionRef.current = next.session;
                BuiltinPlayerTracks().then((list) => setTracks(list || [])).catch(() => setTracks([]));
            }
            // After release, keep showing the chosen spot until mpv reports it.
            const pendingPos = dragPosRef.current;
            if (!drag.current.active && pendingPos !== null
                && (Math.abs(next.position - pendingPos) < 1.5 || Date.now() > drag.current.settleUntil)) {
                showDragPos(null);
            }
        }, 200);
        return () => window.clearInterval(timer);
    }, []);

    const duration = status?.duration || 0;
    const position =dragPos ?? status?.position ?? openInfo?.start ?? 0;
    const paused = status?.paused ?? false;
    const speed = status?.speed || 1;

    // ---- controls visibility ----

    const revealControls = useCallback(() => {
        setControlsVisible(true);
        window.clearTimeout(hideTimerRef.current);
        hideTimerRef.current = window.setTimeout(() => {
            if (!drag.current.active && !(statusRef.current?.paused ?? false)) {
                setControlsVisible(false);
            }
        }, CONTROLS_HIDE_MS);
    }, []);

    useEffect(() => {
        revealControls();
        return () => window.clearTimeout(hideTimerRef.current);
    }, [revealControls]);

    const keepControls = paused || settingsOpen || Boolean(openError || status?.error);
    const showControls = controlsVisible || keepControls;

    useEffect(() => {
        if (status?.loaded) {
            void BuiltinPlayerSet('sub-margin-y', String(showControls ? SUB_MARGIN_WITH_CONTROLS : SUB_MARGIN_DEFAULT));
        }
    }, [showControls, status?.loaded, status?.session]);

    // ---- progress bar ----

    const positionFromEvent = (event: React.PointerEvent) => {
        const bar = barRef.current;
        if (!bar || duration <= 0) {
            return 0;
        }
        const rect = bar.getBoundingClientRect();
        const ratio = Math.min(1, Math.max(0, (event.clientX - rect.left) / rect.width));
        return ratio * duration;
    };

    const dragTo = (target: number) => {
        const state = drag.current;
        state.target = target;
        showDragPos(target);
        void BuiltinPlayerSeek(target, false);
        // Holding still while pressed refines the preview to the exact frame.
        window.clearTimeout(state.holdTimer);
        state.holdTimer = window.setTimeout(() => {
            if (drag.current.active) {
                void BuiltinPlayerSeek(drag.current.target, true);
            }
        }, HOLD_REFINE_MS);
    };

    const handlePointerDown = (event: React.PointerEvent<HTMLDivElement>) => {
        if (duration <= 0 || event.button !== 0) {
            return;
        }
        event.currentTarget.setPointerCapture(event.pointerId);
        drag.current.active = true;
        drag.current.wasPaused = statusRef.current?.paused ?? false;
        drag.current.startPos = dragPosRef.current ?? statusRef.current?.position ?? 0;
        void BuiltinPlayerSetDragging(true);
        void BuiltinPlayerSet('pause', 'yes');
        dragTo(positionFromEvent(event));
    };

    const handlePointerMove = (event: React.PointerEvent<HTMLDivElement>) => {
        const bar = barRef.current;
        if (bar && duration > 0) {
            setHover({ x: event.clientX - bar.getBoundingClientRect().left, pos: positionFromEvent(event) });
        }
        if (drag.current.active) {
            const target = positionFromEvent(event);
            if (Math.abs(target - drag.current.target) >= 0.05) {
                dragTo(target);
            }
        }
    };

    const handlePointerUp = (event: React.PointerEvent<HTMLDivElement>) => {
        const state = drag.current;
        if (!state.active) {
            return;
        }
        window.clearTimeout(state.holdTimer);
        state.active = false;
        const target = positionFromEvent(event);
        state.settleUntil = Date.now() + SETTLE_TIMEOUT_MS;
        showDragPos(target);
        void BuiltinPlayerSeek(target, true);
        void BuiltinPlayerSetDragging(false);
        if (!state.wasPaused) {
            void BuiltinPlayerSet('pause', 'no');
        }
        revealControls();
    };

    // ---- actions ----

    const togglePause = useCallback(() => {
        void BuiltinPlayerSet('pause', statusRef.current?.paused ? 'no' : 'yes');
        revealControls();
    }, [revealControls]);

    const toggleFullscreen = useCallback(() => {
        const next = !fullscreenRef.current;
        fullscreenRef.current = next;
        setFullscreen(next);
        if (next) {
            WindowFullscreen();
        } else {
            WindowUnfullscreen();
        }
    }, []);

    const jump = useCallback((delta: number) => {
        const current = statusRef.current;
        if (!current?.duration) {
            return;
        }
        const target = Math.min(current.duration, Math.max(0, (dragPosRef.current ?? current.position) + delta));
        drag.current.settleUntil = Date.now() + SETTLE_TIMEOUT_MS;
        showDragPos(target);
        void BuiltinPlayerSeek(target, true);
        revealControls();
    }, [revealControls]);

    const applyVolume = useCallback((level: number, muted: boolean) => {
        const next = { volume: Math.round(Math.min(100, Math.max(0, level))), muted };
        volumeRef.current = next;
        setVolume(next);
        persistVolume(next.volume, next.muted);
        void BuiltinPlayerSet('volume', String(next.volume));
        void BuiltinPlayerSet('mute', next.muted ? 'yes' : 'no');
        revealControls();
    }, [revealControls]);

    const changeVolume = useCallback((delta: number) => {
        applyVolume(volumeRef.current.volume + delta, false);
    }, [applyVolume]);

    const toggleMute = useCallback(() => {
        applyVolume(volumeRef.current.volume, !volumeRef.current.muted);
    }, [applyVolume]);

    const goTo = useCallback((targetId: string) => {
        if (targetId) {
            setNextCardVisible(false);
            setPlayerMedia(targetId);
        }
    }, []);

    const selectTrack = (kind: 'aid' | 'sid', id: number | 'no') => {
        void BuiltinPlayerSet(kind, String(id)).then(() => BuiltinPlayerTracks()).then((list) => setTracks(list || []));
    };

    const openExternal = () => {
        BuiltinPlayerOpenExternal()
            .catch((error) => console.error(error))
            .finally(() => closePlayer());
    };

    const handleSurfaceClick = () => {
        if (settingsOpen) {
            setSettingsOpen(false);
            return;
        }
        window.clearTimeout(clickTimerRef.current);
        clickTimerRef.current = window.setTimeout(togglePause, 220);
    };

    const handleSurfaceDoubleClick = () => {
        window.clearTimeout(clickTimerRef.current);
        toggleFullscreen();
    };

    useEffect(() => {
        const handleKey = (event: KeyboardEvent) => {
            let handled = true;
            switch (event.key) {
                case ' ':
                case 'k':
                case 'K':
                    togglePause();
                    break;
                case 'ArrowLeft':
                    jump(-5);
                    break;
                case 'ArrowRight':
                    jump(5);
                    break;
                case 'ArrowUp':
                    changeVolume(5);
                    break;
                case 'ArrowDown':
                    changeVolume(-5);
                    break;
                case 'm':
                case 'M':
                    toggleMute();
                    break;
                case 'PageUp':
                    goTo(prevId);
                    break;
                case 'PageDown':
                    goTo(nextId);
                    break;
                case 'f':
                case 'F':
                    toggleFullscreen();
                    break;
                case 's':
                case 'S':
                    setShowStats((value) => !value);
                    break;
                case 'Escape':
                    if (settingsOpen) {
                        setSettingsOpen(false);
                    } else if (fullscreenRef.current) {
                        toggleFullscreen();
                    } else {
                        closePlayer();
                    }
                    break;
                default:
                    handled = false;
            }
            if (handled) {
                event.preventDefault();
                event.stopPropagation();
            }
        };
        // Capture phase so the pages underneath don't also react (e.g. Esc).
        window.addEventListener('keydown', handleKey, true);
        return () => window.removeEventListener('keydown', handleKey, true);
    }, [changeVolume, goTo, jump, nextId, prevId, settingsOpen, toggleFullscreen, toggleMute, togglePause]);

    const errorText = openError || openInfo?.error || status?.error || '';
    const toPercent = (seconds: number) => (duration > 0 ? Math.min(100, Math.max(0, (seconds / duration) * 100)) : 0);
    const progress = toPercent(position);
    const dragging = drag.current.active && dragPos !== null;
    const dragDelta = dragging ? position - drag.current.startPos : 0;
    const title = media?.title || openInfo?.title || status?.title || '';
    const meta = media ? formatMediaMeta(media) : '';
    const audioTracks = tracks.filter((track) => track.type === 'audio');
    const subTracks = tracks.filter((track) => track.type === 'sub');
    const subOff = subTracks.every((track) => !track.selected);
    const volumeShown = volume.muted ? 0 : volume.volume;

    return createPortal(
        <div
            className={`inline-player ${showControls ? '' : 'controls-hidden'} ${fullscreen ? 'fullscreen' : ''}`.trim()}
            onMouseMove={revealControls}
        >
            <div
                className="inline-player-top"
                // The library's title bar is hidden while playing, so this bar moves the
                // frameless window instead (see --wails-draggable in the CSS).
                onDoubleClick={(event) => {
                    if (!fullscreenRef.current && !(event.target as HTMLElement).closest('button')) {
                        WindowToggleMaximise();
                    }
                }}
            >
                <button type="button" className="inline-player-icon" onClick={() => closePlayer()} title="返回片库 (Esc)" aria-label="返回片库">
                    <ChevronLeft size={22} />
                </button>
                <div className="inline-player-heading">
                    <span className="inline-player-title">{title || '正在打开…'}</span>
                    {meta && <span className="inline-player-meta">{meta}</span>}
                </div>
                {queue.length > 1 && index >= 0 && (
                    <span className="inline-player-index">{index + 1} / {queue.length}</span>
                )}
            </div>

            <div
                className="inline-player-surface"
                onClick={handleSurfaceClick}
                onDoubleClick={handleSurfaceDoubleClick}
                onWheel={(event) => changeVolume(event.deltaY < 0 ? 5 : -5)}
            >
                {errorText ? (
                    <div className="inline-player-message">
                        <div>{errorText}</div>
                        {nextId && <div className="inline-player-message-hint">按 PageDown 或点「下一部」继续</div>}
                    </div>
                ) : !status?.loaded ? (
                    <div className="inline-player-message">正在打开…</div>
                ) : null}
            </div>

            {showStats && status && (
                <div className="inline-player-stats">
                    <div>起播出画：{status.open_ms ? `${Math.round(status.open_ms)} ms` : '—'}</div>
                    <div>
                        拖动出画：
                        {status.keyframe_seeks > 0
                            ? `中位 ${Math.round(status.keyframe_median_ms)} / P90 ${Math.round(status.keyframe_p90_ms)} ms，${status.keyframe_seeks} 次`
                            : '—'}
                    </div>
                    <div>
                        精确定位：
                        {status.exact_seeks > 0
                            ? `${status.exact_within_1s}/${status.exact_seeks} 次 ≤1 s，最长 ${Math.round(status.exact_max_ms)} ms`
                            : '—'}
                    </div>
                </div>
            )}

            <div className="inline-player-bottom">
                <div
                    ref={barRef}
                    className={`inline-player-bar ${dragging ? 'dragging' : ''}`.trim()}
                    onPointerDown={handlePointerDown}
                    onPointerMove={handlePointerMove}
                    onPointerUp={handlePointerUp}
                    onPointerCancel={handlePointerUp}
                    onPointerLeave={() => setHover(null)}
                >
                    <div className="inline-player-bar-track">
                        {dragging && (
                            <div className="inline-player-bar-origin" style={{ left: `${toPercent(drag.current.startPos)}%` }} />
                        )}
                        <div className="inline-player-bar-fill" style={{ width: `${progress}%` }} />
                        <div className="inline-player-bar-thumb" style={{ left: `${progress}%` }} />
                    </div>
                    {dragging ? (
                        <div className="inline-player-bar-bubble" style={{ left: `clamp(48px, ${progress}%, calc(100% - 48px))` }}>
                            <span className="inline-player-bar-bubble-time">{formatPlaybackTime(position)}</span>
                            <span className="inline-player-bar-bubble-delta">
                                {dragDelta < 0 ? '−' : '+'}{formatPlaybackTime(Math.abs(dragDelta))}
                            </span>
                        </div>
                    ) : hover && (
                        <div className="inline-player-bar-tip" style={{ left: hover.x }}>
                            {formatPlaybackTime(hover.pos)}
                        </div>
                    )}
                </div>

                <div className="inline-player-controls">
                    <div className="inline-player-group">
                        <button type="button" className="inline-player-icon" onClick={() => goTo(prevId)} disabled={!prevId} title="上一部 (PageUp)" aria-label="上一部">
                            <SkipBack size={20} fill="currentColor" />
                        </button>
                        <button type="button" className="inline-player-play" onClick={togglePause} title="播放/暂停 (空格)" aria-label={paused ? '播放' : '暂停'}>
                            {paused ? <Play size={20} fill="currentColor" /> : <Pause size={20} fill="currentColor" />}
                        </button>
                        <div
                            className="inline-player-next-anchor"
                            onMouseEnter={() => setNextCardVisible(true)}
                            onMouseLeave={() => setNextCardVisible(false)}
                        >
                            <button type="button" className="inline-player-icon" onClick={() => goTo(nextId)} disabled={!nextId} title="下一部 (PageDown)" aria-label="下一部">
                                <SkipForward size={20} fill="currentColor" />
                            </button>
                            {nextCardVisible && nextId && (
                                <div className="inline-player-next-card">
                                    {nextMedia?.poster_path ? (
                                        <img className="inline-player-next-poster" src={toLocalAssetUrl(nextMedia.poster_path)} alt="" />
                                    ) : (
                                        <div className="inline-player-next-poster placeholder" />
                                    )}
                                    <div className="inline-player-next-text">
                                        <span className="inline-player-next-label">下一部 · PageDown</span>
                                        <span className="inline-player-next-title">{nextMedia?.title || '…'}</span>
                                        {nextMedia && <span className="inline-player-next-meta">{formatMediaMeta(nextMedia)}</span>}
                                    </div>
                                </div>
                            )}
                        </div>

                        <div className="inline-player-volume">
                            <button type="button" className="inline-player-icon" onClick={toggleMute} title="静音 (M)" aria-label="静音">
                                {volumeShown === 0 ? <VolumeX size={20} /> : <Volume2 size={20} />}
                            </button>
                            <input
                                type="range"
                                min={0}
                                max={100}
                                value={volumeShown}
                                style={{ '--level': `${volumeShown}%` } as React.CSSProperties}
                                onChange={(event) => applyVolume(Number(event.target.value), false)}
                                aria-label="音量"
                            />
                        </div>
                        <span className="inline-player-time">
                            {formatPlaybackTime(position)}
                            <span className="inline-player-time-total"> / {formatPlaybackTime(duration)}</span>
                        </span>
                    </div>

                    <span className="inline-player-spacer" />

                    <div className="inline-player-group">
                        <div className="inline-player-menu-anchor">
                            <button type="button" className="inline-player-pill" onClick={() => setSettingsOpen((open) => !open)} title="倍速、字幕和音轨">
                                {Number.isInteger(speed) ? `${speed}.0×` : `${speed}×`}
                            </button>
                            <button
                                type="button"
                                className={`inline-player-icon ${settingsOpen ? 'active' : ''}`.trim()}
                                onClick={() => setSettingsOpen((open) => !open)}
                                title="字幕和音轨"
                                aria-label="字幕和音轨"
                            >
                                <Subtitles size={20} />
                            </button>
                            {settingsOpen && (
                                <div className="inline-player-panel">
                                    <div className="inline-player-panel-cols">
                                        <div className="inline-player-panel-col">
                                            <div className="inline-player-panel-label">字幕</div>
                                            {subTracks.length === 0 ? (
                                                <div className="inline-player-panel-empty">这部片没有字幕</div>
                                            ) : (
                                                <>
                                                    <button type="button" className={`inline-player-option ${subOff ? 'selected' : ''}`.trim()} onClick={() => selectTrack('sid', 'no')}>
                                                        {subOff && <Check size={15} />}
                                                        <span>关闭</span>
                                                    </button>
                                                    {subTracks.map((track) => (
                                                        <button type="button" key={track.id} className={`inline-player-option ${track.selected ? 'selected' : ''}`.trim()} onClick={() => selectTrack('sid', track.id)}>
                                                            {track.selected && <Check size={15} />}
                                                            <span>{trackLabel(track)}</span>
                                                        </button>
                                                    ))}
                                                </>
                                            )}
                                        </div>
                                        {audioTracks.length > 1 && (
                                            <div className="inline-player-panel-col">
                                                <div className="inline-player-panel-label">音轨</div>
                                                {audioTracks.map((track) => (
                                                    <button type="button" key={track.id} className={`inline-player-option ${track.selected ? 'selected' : ''}`.trim()} onClick={() => selectTrack('aid', track.id)}>
                                                        {track.selected && <Check size={15} />}
                                                        <span>{trackLabel(track)}</span>
                                                    </button>
                                                ))}
                                            </div>
                                        )}
                                    </div>
                                    <div className="inline-player-panel-divider" />
                                    <div className="inline-player-panel-label">倍速</div>
                                    <div className="inline-player-speeds">
                                        {SPEEDS.map((value) => (
                                            <button
                                                type="button"
                                                key={value}
                                                className={Math.abs(speed - value) < 0.01 ? 'selected' : ''}
                                                onClick={() => void BuiltinPlayerSet('speed', String(value))}
                                            >
                                                {value}×
                                            </button>
                                        ))}
                                    </div>
                                </div>
                            )}
                        </div>
                        <button type="button" className="inline-player-icon" onClick={openExternal} title="用外部播放器（PotPlayer）打开" aria-label="用外部播放器打开">
                            <ExternalLink size={20} />
                        </button>
                        <button type="button" className="inline-player-icon" onClick={toggleFullscreen} title="全屏 (F)" aria-label="全屏">
                            {fullscreen ? <Minimize size={20} /> : <Maximize size={20} />}
                        </button>
                    </div>
                </div>
            </div>

        </div>,
        document.body,
    );
};

export default InlinePlayer;
