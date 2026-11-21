// Shared state for the built-in player.
//
// Play buttons keep calling PlayMedia; when built-in playback is on, the backend
// answers with a "player:open-builtin" event. Just before calling PlayMedia a
// list entry registers its queue (the film order the user is looking at), so the
// player can step to the previous / next film and, on exit, the poster wall can
// scroll back to the last film watched.

export type PlayerQueueSource = {
    // Identifies the list (e.g. the poster wall's query); used to reveal on exit.
    key: string;
    // Loads the full ordered list of media IDs.
    load: () => Promise<string[]>;
};

export type PlayerState = {
    open: boolean;
    mediaId: string;
    selectedFile: { mediaId: string; path: string } | null;
    queue: string[];
    queueKey: string;
    // Bumps on every open so the player restarts even for the same film.
    openVersion: number;
};

export type PlayerExit = { mediaId: string; queueKey: string; queue: string[]; version: number };

const PENDING_TTL_MS = 10_000;

let state: PlayerState = { open: false, mediaId: '', selectedFile: null, queue: [], queueKey: '', openVersion: 0 };
let lastExit: PlayerExit | null = null;
let pending: { mediaId: string; source: PlayerQueueSource; at: number } | null = null;
const listeners = new Set<() => void>();

const emit = () => listeners.forEach((listener) => listener());

export const subscribePlayer = (listener: () => void) => {
    listeners.add(listener);
    return () => {
        listeners.delete(listener);
    };
};

export const getPlayerState = () => state;
export const getLastPlayerExit = () => lastExit;

// Called by a list entry right before PlayMedia.
export const registerPlayerQueue = (mediaId: string, source: PlayerQueueSource | undefined) => {
    pending = source ? { mediaId, source, at: Date.now() } : null;
};

// Called when the backend asks to open the built-in player.
export const openPlayer = (mediaId: string, filePath: string) => {
    const match = pending && pending.mediaId === mediaId && Date.now() - pending.at < PENDING_TTL_MS ? pending : null;
    pending = null;
    state = {
        open: true,
        mediaId,
        selectedFile: filePath ? { mediaId, path: filePath } : null,
        queue: [mediaId],
        queueKey: match?.source.key || '',
        openVersion: state.openVersion + 1,
    };
    emit();
    if (!match) {
        return;
    }
    const version = state.openVersion;
    match.source.load().then((ids) => {
        if (state.openVersion !== version || !Array.isArray(ids) || !ids.includes(mediaId)) {
            return;
        }
        state = { ...state, queue: ids };
        emit();
    }).catch((error) => console.error('load player queue failed', error));
};

// The player moved to another film of its queue.
export const setPlayerMedia = (mediaId: string) => {
    if (!state.open || state.mediaId === mediaId) {
        return;
    }
    state = { ...state, mediaId };
    emit();
};

export const closePlayer = () => {
    if (!state.open) {
        return;
    }
    lastExit = {
        mediaId: state.mediaId,
        queueKey: state.queueKey,
        queue: state.queue,
        version: (lastExit?.version || 0) + 1,
    };
    state = { ...state, open: false };
    emit();
};
