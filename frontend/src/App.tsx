import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from 'react';
import { Check, Info, Loader2, Play, TriangleAlert, X } from 'lucide-react';
import './App.css';
import './library-refine.css';
import './navi-redesign.css';
import {
    BackfillActorAvatars,
    ClearActorAvatar,
    CycleActorAvatar,
    GetActorStats,
    GetDesktopSettings,
    GetGenreStats,
    CountTaggedMedia,
    GetFilterFacets,
    GetMediaDetail,
    GetLibraries,
    PlayRandomLibraryMedia,
    ScanLibraryWithMode,
    SelectActorAvatarFile,
    SetActorAvatarFromFile,
    SetActorAvatarFromURL,
} from "../wailsjs/go/main/App";
import { EventsOn, WindowSetDarkTheme, WindowSetTitle } from "../wailsjs/runtime/runtime";
import ActorAvatarURLModal from './components/ActorAvatarURLModal';
import Sidebar from './components/Sidebar';
import TopBar from './components/TopBar';
import MediaGrid, { getMediaListCacheKey, type MediaGridMutation } from './components/MediaGrid';
import CategoryGrid, {
    type CategorySortField,
    type CategoryStats,
    type CategoryViewMode,
} from './components/CategoryGrid';
import SettingsPage from './components/SettingsPage';
import TagsPage from './components/TagsPage';
import AssistantPage, { askAssistantAbout } from './components/AssistantPage';
import { FilterConditionBar, FilterPanel, type FilterFacets } from './components/FilterPanel';
import LibraryModal from './components/LibraryModal';
import LibraryEditModal from './components/LibraryEditModal';
import MediaDetail from './components/MediaDetail';
import InlinePlayer from './components/InlinePlayer';
import { getPlayerState, openPlayer, subscribePlayer, type PlayerQueueSource } from './utils/playerStore';
import {
    loadInitialLibraryState,
    mergeMediaIntoCachedMediaLists,
    persistCurrentLibraryID,
    persistLibraries,
} from './utils/persistentCache';
import { mergeMediaDetailCacheEntry, mergeMediaStateCacheEntry, seedMediaDetailCache } from './utils/mediaDetailCache';
import {
    applyMediaStateUpdate,
    getChangedMediaStateFields,
    normalizeMediaStateEvent,
    type MediaStateUpdate,
} from './utils/mediaPlaybackState';
import { markComponentRender } from './utils/performanceDiagnostics';
import type { StatusKind } from './types/status';
import { putBoundedScrollState } from './utils/listViewState';
import { getTopBarBackLabel } from './utils/filterNavigation';
import {
    countUserFilterConditions,
    EMPTY_USER_FILTER,
    getUserTagsSnapshot,
    isUserFilterEmpty,
    loadSavedFilters,
    loadUserTags,
    persistSavedFilters,
    subscribeUserTags,
    type SavedFilter,
    type UserFilter,
} from './utils/userTags';
import { formatLastScanLabel, formatLibrarySize } from './utils/library';
import { shouldReplaceActorFilterOnSearchChange } from './utils/mediaSearch';
import {
    loadSortPreferences,
    persistSortPreferences,
    type SortConfig,
    type SortField,
    type SortOrder,
    type SortViewName,
} from './utils/sortPreferences';
import ScanTaskPanel from './components/ScanTaskPanel';
import FFmpegNotice from './components/FFmpegNotice';
import { scanProgressStore } from './utils/scanProgressStore';
import {
	activateScanTaskFromEvent,
	activateScanTaskFromResponse,
	beginScanRequest,
	clearScanTaskLifecycle,
	completeScanTask,
	createScanTaskLifecycle,
	isCurrentScanEvent,
    registerScanEventListeners,
    scanEventIdentity,
} from './utils/scanTaskEvents';

type ViewName = 'libs' | 'settings' | 'actor' | 'genre' | 'watched' | 'favorite' | 'tags' | 'assistant';
type StatusAction = { label: string; onClick: () => void };
type StatusToast = { text: string; kind: StatusKind; action?: StatusAction } | null;
type GlobalBackfillToast = {
    taskID: string;
    mediaID: string;
    kind: 'running' | 'success' | 'error';
    title: string;
    meta: string;
    progress: number;
} | null;
type SortOption = { field: SortField; label: string };
type FilterState = { type: string; value: string; label: string; showHeaderLabel?: boolean } | null;
type FilterReturnContext = {
    view: ViewName;
    media: any | null;
    playQueue?: PlayerQueueSource;
    searchKeyword: string;
    filter: FilterState;
} | null;
const APP_TITLE = 'Navi';

// 刮削事件是成串来的：先攒 1.2s，且两次真正的刷新之间至少隔 2s。
const METADATA_REFRESH_DEBOUNCE_MS = 1200;
// 补全一整个库要跑几分钟，每 2 秒重排一次网格纯属噪音：卡片会在眼前跳。
// 拉到 15 秒，既不至于让新补好的信息迟迟不出现，也不会一直动。
const METADATA_REFRESH_MIN_INTERVAL_MS = 15000;

const VIEW_LABELS: Record<Exclude<ViewName, 'libs'>, string> = {
    settings: '设置',
    tags: '我的标签',
    actor: '演员',
    genre: '类别',
    watched: '已看',
    favorite: '收藏',
    assistant: 'AI 助手',
};

const FILTER_KIND_LABELS: Record<string, string> = {
    actor: '演员',
    genre: '类别',
    series: '系列',
    watched: '已看',
    favorite: '收藏',
};

const EMPTY_CATEGORY_STATS: CategoryStats = { total: 0, withImage: 0, works: 0 };

// 演员/类别页的排序维度与媒体列表不同，所以不复用 SortField。
const CATEGORY_SORT_OPTIONS: Array<{ field: string; label: string }> = [
    { field: 'count', label: '作品数' },
    { field: 'name', label: '名称' },
];

const SEARCH_INPUT_VIEWS = new Set<ViewName>(['libs', 'watched', 'favorite', 'actor', 'genre']);
const MEDIA_ACTION_VIEWS = new Set<ViewName>(['libs', 'watched', 'favorite']);

const LIBRARY_SORT_OPTIONS: SortOption[] = [
    { field: 'created_at', label: '加入日期' },
    { field: 'release_date', label: '发行日期' },
    { field: 'video_codec', label: '视频编码' },
    { field: 'last_watched', label: '观看时间' },
    { field: 'my_rating', label: '我的评分' },
    { field: 'rated_at', label: '打分时间' },
];

const WATCHED_SORT_OPTIONS: SortOption[] = [
    { field: 'last_watched', label: '观看时间' },
    { field: 'created_at', label: '加入日期' },
    { field: 'rating', label: '评分' },
    { field: 'my_rating', label: '我的评分' },
    { field: 'rated_at', label: '打分时间' },
];

const FAVORITE_SORT_OPTIONS: SortOption[] = [
    { field: 'favorite_at', label: '收藏时间' },
    { field: 'created_at', label: '加入日期' },
    { field: 'rating', label: '评分' },
    { field: 'my_rating', label: '我的评分' },
    { field: 'rated_at', label: '打分时间' },
];

const formatError = (error: unknown) => {
    if (error instanceof Error && error.message) {
        return error.message;
    }
    if (typeof error === 'string') {
        return error;
    }
    return '未知错误';
};

const getMediaGridScrollKey = (
    libraryId: string,
    view: ViewName,
    keyword: string,
    sortField: SortField,
    sortOrder: SortOrder,
    filter: FilterState,
    userFilter: UserFilter,
) => {
    const normalizedLibraryID = typeof libraryId === 'string' ? libraryId.trim() : '';
    if (!normalizedLibraryID) {
        return '';
    }

    if (view === 'watched') {
        return getMediaListCacheKey(normalizedLibraryID, keyword, sortField, sortOrder, 'watched', 'true', userFilter);
    }

    if (view === 'favorite') {
        return getMediaListCacheKey(normalizedLibraryID, keyword, sortField, sortOrder, 'favorite', 'true', userFilter);
    }

    if (view !== 'libs') {
        return '';
    }

    return getMediaListCacheKey(
        normalizedLibraryID,
        keyword,
        sortField,
        sortOrder,
        filter?.type || '',
        filter?.value || '',
        userFilter,
    );
};

function App() {
    markComponentRender('App');
    const initialLibraryStateRef = useRef<ReturnType<typeof loadInitialLibraryState> | null>(null);
    if (!initialLibraryStateRef.current) {
        initialLibraryStateRef.current = loadInitialLibraryState();
    }
    const initialLibraryState = initialLibraryStateRef.current;
    const [layoutVersion, setLayoutVersion] = useState(0);
    const [contentRefreshVersion, setContentRefreshVersion] = useState(0);
    const [backfillingAvatars, setBackfillingAvatars] = useState(false);
    const [avatarURLTarget, setAvatarURLTarget] = useState<{ personID: string; name: string } | null>(null);
    const [avatarURLSubmitting, setAvatarURLSubmitting] = useState(false);
    const [view, setView] = useState<ViewName>('libs');
    const [libraries, setLibraries] = useState<any[]>(() => initialLibraryState.libraries);
    const [currentLib, setCurrentLib] = useState<any>(() => initialLibraryState.currentLibrary);
    const [scanRequestPendingLibraryID, setScanRequestPendingLibraryID] = useState('');
    const playerOpen = useSyncExternalStore(subscribePlayer, () => getPlayerState().open);
    const activeScan = useSyncExternalStore(
        scanProgressStore.subscribe,
        () => scanProgressStore.getSnapshot(currentLib?.id || ''),
        () => null,
    );
    const [searchKeyword, setSearchKeyword] = useState('');
    const [debouncedMediaSearch, setDebouncedMediaSearch] = useState('');
    const [showLibModal, setShowLibModal] = useState(false);
    const [editingLib, setEditingLib] = useState<any>(null);
    const [selectedMedia, setSelectedMedia] = useState<any>(null);
    const [detailPlayQueue, setDetailPlayQueue] = useState<PlayerQueueSource>();
    const [statusToast, setStatusToast] = useState<StatusToast>(null);
    const [globalBackfillToast, setGlobalBackfillToast] = useState<GlobalBackfillToast>(null);
    const [mediaCount, setMediaCount] = useState(() => {
        const initialCount = initialLibraryState.currentLibrary?.media_count;
        return typeof initialCount === 'number' ? initialCount : 0;
    });
    const [activeFilter, setActiveFilter] = useState<FilterState>(null);
    const [filterReturnContext, setFilterReturnContext] = useState<FilterReturnContext>(null);
    const [categoryStats, setCategoryStats] = useState<CategoryStats>(EMPTY_CATEGORY_STATS);
    const [categorySort, setCategorySort] = useState<{ field: CategorySortField; order: SortOrder }>(
        { field: 'count', order: 'desc' },
    );
    const [categoryViewMode, setCategoryViewMode] = useState<CategoryViewMode>('grid');
    const [sortStateByView, setSortStateByView] = useState<Record<SortViewName, SortConfig>>(() => loadSortPreferences());
    const [gridScrollTops, setGridScrollTops] = useState<Record<string, number>>({});
    const [listMutation, setListMutation] = useState<MediaGridMutation | null>(null);
    const [latestMediaStateUpdate, setLatestMediaStateUpdate] = useState<MediaStateUpdate | null>(null);
    // 「我的评分 / 我的标签」筛选：每个库各一套条件，切库清空、切页保留
    const [userFilter, setUserFilter] = useState<UserFilter>(EMPTY_USER_FILTER);
    const [filterPanelOpen, setFilterPanelOpen] = useState(false);
    const [filterFacets, setFilterFacets] = useState<FilterFacets | null>(null);
    const [savedFilters, setSavedFilters] = useState<SavedFilter[]>(() => loadSavedFilters());
    const [taggedMediaCount, setTaggedMediaCount] = useState(0);
    const userTags = useSyncExternalStore(subscribeUserTags, getUserTagsSnapshot);
    const scanStartedAtRef = useRef<number | null>(null);
    const scanModeRef = useRef<string>('');
    const scanRequestPendingRef = useRef(new Set<string>());
    const scanTaskLifecycleRef = useRef(createScanTaskLifecycle());
    const resetTitleTimerRef = useRef<number | null>(null);
    const metadataRefreshTimerRef = useRef<number | null>(null);
    const lastContentRefreshAtRef = useRef(0);
    const statusTimerRef = useRef<number | null>(null);
    const backfillToastTimerRef = useRef<number | null>(null);
    const currentLibRef = useRef<any>(null);
    const mediaStateByIDRef = useRef(new Map<string, MediaStateUpdate>());

    const setAppTitle = (title: string) => {
        WindowSetTitle(title);
    };

    const currentSortView: SortViewName = view === 'watched' || view === 'favorite' ? view : 'libs';
    const { field: sortField, order: sortOrder } = sortStateByView[currentSortView];
    const currentSortOptions = currentSortView === 'watched'
        ? WATCHED_SORT_OPTIONS
        : currentSortView === 'favorite'
            ? FAVORITE_SORT_OPTIONS
            : LIBRARY_SORT_OPTIONS;
    const mediaSearchKeyword = searchKeyword.trim() ? debouncedMediaSearch : '';
    const currentGridScrollKey = getMediaGridScrollKey(
        currentLib?.id,
        view,
        mediaSearchKeyword,
        sortField,
        sortOrder,
        activeFilter,
        userFilter,
    );
    const currentGridScrollTop = currentGridScrollKey ? (gridScrollTops[currentGridScrollKey] || 0) : 0;

    const handleGridScrollPositionChange = useCallback((scrollTop: number) => {
        if (!currentGridScrollKey) {
            return;
        }

        const normalizedScrollTop = Number.isFinite(scrollTop) ? Math.max(0, scrollTop) : 0;
        setGridScrollTops((prev) => {
            if (prev[currentGridScrollKey] === normalizedScrollTop) {
                return prev;
            }

            return putBoundedScrollState(prev, currentGridScrollKey, normalizedScrollTop);
        });
    }, [currentGridScrollKey]);

    // 筛选面板在媒体库页，已看 / 收藏 / 演员 / 类别页复用同一个按钮，条件叠在该页范围之上
    const listFilterType = view === 'watched' ? 'watched' : view === 'favorite' ? 'favorite' : (activeFilter?.type || '');
    const listFilterValue = view === 'watched' || view === 'favorite' ? 'true' : (activeFilter?.value || '');
    const showFilterButton = view === 'libs' || view === 'watched' || view === 'favorite';
    const userFilterConditionCount = countUserFilterConditions(userFilter);

    useEffect(() => {
        void loadUserTags();
    }, []);

    useEffect(() => {
        const updateBackfillToast = (task: any, terminal: boolean) => {
            const taskID = typeof task?.id === 'string' ? task.id : '';
            const mediaID = typeof task?.media_id === 'string' ? task.media_id : '';
            if (!taskID || !mediaID) return;
            const result = task?.result || {};
            const options = task?.options || {};
            const done = (result.image_success || 0) + (result.image_skipped || 0) + (result.image_failed || 0) + (result.trailer_status === 'success' ? 1 : 0);
            const total = Math.max(1, (options.want_trailer ? 1 : 0) + (options.want_preview_images ? result.image_total || 0 : 0));
            const failed = task.status === 'failed' || task.status === 'canceled';
            const completed = task.status === 'completed';
            const meta = terminal
                ? completed
                    ? `新增 ${result.trailer_status === 'success' ? '1 个预告片' : '0 个预告片'}、${result.image_success || 0} 张剧照`
                    : task.message || (result.errors || []).join('；') || '补齐未完成'
                : result.image_success
                    ? `剧照 已补 ${result.image_success} 张`
                    : result.trailer_status === 'success'
                        ? '预告片已完成'
                        : result.stage === 'provider'
                            ? '正在查询来源'
                            : '准备下载';
            setGlobalBackfillToast({
                taskID,
                mediaID,
                kind: failed ? 'error' : completed ? 'success' : 'running',
                title: failed ? (task.status === 'canceled' ? '已停止补齐' : '补齐失败') : completed ? '补齐完成' : '正在补齐媒体资源',
                meta,
                progress: terminal ? 1 : Math.min(1, done / total),
            });
            if (backfillToastTimerRef.current !== null) {
                window.clearTimeout(backfillToastTimerRef.current);
                backfillToastTimerRef.current = null;
            }
            if (terminal) {
                backfillToastTimerRef.current = window.setTimeout(() => {
                    setGlobalBackfillToast(null);
                    backfillToastTimerRef.current = null;
                }, 5000);
            }
        };
        const unsubscribeProgress = EventsOn('media-resource-backfill-progress', (task: any) => updateBackfillToast(task, false));
        const unsubscribeFinished = EventsOn('media-resource-backfill-finished', (task: any) => updateBackfillToast(task, true));
        return () => {
            unsubscribeProgress();
            unsubscribeFinished();
            if (backfillToastTimerRef.current !== null) {
                window.clearTimeout(backfillToastTimerRef.current);
                backfillToastTimerRef.current = null;
            }
        };
    }, []);

    // 标签页的顶栏计数：标签数来自缓存，覆盖部数要问后端。
    // contentRefreshVersion 在标签增删改之后会 +1，跟着重算。
    useEffect(() => {
        if (view !== 'tags') {
            return;
        }
        void loadUserTags(true);
        CountTaggedMedia().then(setTaggedMediaCount).catch((error: unknown) => console.error(error));
    }, [view, contentRefreshVersion]);

    // 切库时清空条件（不同库的标签命中完全不同，留着只会莫名其妙筛出 0 部）
    useEffect(() => {
        setUserFilter(EMPTY_USER_FILTER);
        setFilterPanelOpen(false);
    }, [currentLib?.id]);

    // 面板开着或已经有条件时才算 facet：这是几条聚合查询，不该在没人看的时候跑
    useEffect(() => {
        if (!currentLib?.id || (!filterPanelOpen && isUserFilterEmpty(userFilter))) {
            setFilterFacets(null);
            return;
        }
        let cancelled = false;
        GetFilterFacets(currentLib.id, mediaSearchKeyword, listFilterType, listFilterValue, userFilter as any)
            .then((facets: any) => {
                if (!cancelled) {
                    setFilterFacets({
                        tags: facets?.tags || {},
                        ratings: facets?.ratings || {},
                        total: Number(facets?.total) || 0,
                    });
                }
            })
            .catch((error: unknown) => console.error(error));
        return () => {
            cancelled = true;
        };
    }, [currentLib?.id, filterPanelOpen, listFilterType, listFilterValue, mediaSearchKeyword, userFilter]);

    const handleSaveCurrentFilter = useCallback((name: string) => {
        const next: SavedFilter = {
            id: `${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
            name,
            libraryID: currentLib?.id || '',
            filter: userFilter,
        };
        setSavedFilters((current) => {
            const updated = [...current, next];
            persistSavedFilters(updated);
            return updated;
        });
    }, [currentLib?.id, userFilter]);

    const handleDeleteSavedFilter = useCallback((id: string) => {
        setSavedFilters((current) => {
            const updated = current.filter((saved) => saved.id !== id);
            persistSavedFilters(updated);
            return updated;
        });
    }, []);

    useEffect(() => {
        const timer = window.setTimeout(() => setDebouncedMediaSearch(searchKeyword.trim()), searchKeyword.trim() ? 250 : 0);
        return () => window.clearTimeout(timer);
    }, [searchKeyword]);

    const scheduleTitleReset = (delay = 3500) => {
        if (resetTitleTimerRef.current) {
            window.clearTimeout(resetTitleTimerRef.current);
        }
        resetTitleTimerRef.current = window.setTimeout(() => {
            setAppTitle(APP_TITLE);
            resetTitleTimerRef.current = null;
        }, delay);
    };

    const updateScanTitle = (data: any, fallbackPrefix: string) => {
        const current = typeof data?.current === 'number' ? data.current : 0;
        const total = typeof data?.total === 'number' ? data.total : 0;
        const elapsedSeconds = scanStartedAtRef.current
            ? Math.max(0, Math.floor((Date.now() - scanStartedAtRef.current) / 1000))
            : 0;
        const ratioText = total > 0 ? `${current}/${total}` : `${current}`;
        const message = typeof data?.message === 'string' ? data.message.trim() : '';
        const suffix = elapsedSeconds > 0 ? `，耗时 ${elapsedSeconds}s` : '';
        const detail = message ? ` ${message}` : '';
        setAppTitle(`${APP_TITLE} - ${fallbackPrefix}${ratioText}${detail}${suffix}`);
    };

    const showStatus = useCallback((msg: string, kind: StatusKind = 'info', action?: StatusAction) => {
        setStatusToast({ text: msg, kind, action });
        if (statusTimerRef.current !== null) {
            window.clearTimeout(statusTimerRef.current);
        }
        statusTimerRef.current = window.setTimeout(() => {
            setStatusToast(null);
            statusTimerRef.current = null;
        }, 5000);
    }, []);

    // 助手要你确认修改时人不在助手页：提醒一下，不然助手会一直等着。
    useEffect(() => {
        if (view === 'assistant') return;
        return EventsOn('assistant-confirm', () => {
            showStatus('助手在等你确认一项修改', 'info', { label: '去确认', onClick: () => setView('assistant') });
        });
    }, [view, showStatus]);

    const startScanForLibrary = async (libraryId: string, mode: string) => {
        scanModeRef.current = mode;
        const generation = beginScanRequest(scanTaskLifecycleRef.current, libraryId);
        const task = await ScanLibraryWithMode(libraryId, mode);
        if (typeof task?.task_id === 'string' && task.task_id) {
            const activated = activateScanTaskFromResponse(scanTaskLifecycleRef.current, libraryId, generation, task.task_id);
            if (activated && !scanProgressStore.getSnapshot(libraryId)) {
                scanProgressStore.set({
                    taskId: task.task_id,
                    libraryId,
                    libraryName: typeof task?.library_name === 'string' ? task.library_name : '',
                    mode: typeof task?.mode === 'string' ? task.mode : mode,
                    phase: 'starting',
                    current: 0,
                    total: 0,
                    message: '正在启动扫描',
                });
            }
        }
    };

    const loadLibraries = async () => {
        try {
            const libs = await GetLibraries();
            const nextLibraries = libs || [];
            setLibraries(nextLibraries);
            setCurrentLib((prev: any) => {
                if (nextLibraries.length === 0) {
                    return null;
                }
                if (!prev) {
                    return nextLibraries[0];
                }
                return nextLibraries.find((lib: any) => lib.id === prev.id) || nextLibraries[0];
            });
            setEditingLib((prev: any) => {
                if (!prev) {
                    return prev;
                }
                return nextLibraries.find((lib: any) => lib.id === prev.id) || null;
            });
        } catch (error) {
            console.error(error);
        }
    };

    useEffect(() => {
        currentLibRef.current = currentLib;
    }, [currentLib]);

    useEffect(() => {
        persistLibraries(libraries);
    }, [libraries]);

    useEffect(() => {
        persistCurrentLibraryID(currentLib?.id || '');
    }, [currentLib]);

    // 没有当前库时顶栏不该还挂着上一个库的部数。两条路都会走到这：删掉最后一个
    // 媒体库，以及启动时本地缓存里的库在后端已经不存在了。
    useEffect(() => {
        if (!currentLib) {
            setMediaCount(0);
        }
    }, [currentLib]);

    useEffect(() => {
        persistSortPreferences(sortStateByView);
    }, [sortStateByView]);

    useEffect(() => {
        let frameId = 0;
        const handleResize = () => {
            window.cancelAnimationFrame(frameId);
            frameId = window.requestAnimationFrame(() => {
                setLayoutVersion((prev) => prev + 1);
            });
        };

        window.addEventListener('resize', handleResize);

        return () => {
            window.removeEventListener('resize', handleResize);
            window.cancelAnimationFrame(frameId);
        };
    }, []);

    useEffect(() => {
        setAppTitle(APP_TITLE);
        WindowSetDarkTheme();
        loadLibraries();

        GetDesktopSettings().then((settings: any) => {
            if (settings?.theme) {
                document.body.className = settings.theme;
            }
        });

        const onScanStart = (data: any) => {
            const { libraryId, taskId } = scanEventIdentity(data);
            if (!libraryId || !taskId || !activateScanTaskFromEvent(scanTaskLifecycleRef.current, data)) {
                return;
            }
            scanProgressStore.set({
                taskId,
                libraryId: typeof data?.library_id === 'string' ? data.library_id : '',
                libraryName: typeof data?.library_name === 'string' ? data.library_name : '',
                mode: typeof data?.mode === 'string' ? data.mode : (scanModeRef.current || ''),
                phase: typeof data?.phase === 'string' ? data.phase : 'started',
                current: typeof data?.current === 'number'
                    ? data.current
                    : (typeof data?.new_found === 'number' ? data.new_found : 0),
                total: typeof data?.total === 'number' ? data.total : 0,
                message: typeof data?.message === 'string' ? data.message : '',
            });
            if (currentLibRef.current?.id !== libraryId) {
                return;
            }
            scanStartedAtRef.current = Date.now();
            updateScanTitle(data, '扫描 ');
        };

        const onScanProgress = (data: any) => {
            const { libraryId } = scanEventIdentity(data);
            if (!isCurrentScanEvent(scanTaskLifecycleRef.current.activeTaskIDs.get(libraryId), data)) {
                return;
            }
            scanProgressStore.update(libraryId, (prev) => ({
                taskId: typeof data?.task_id === 'string' ? data.task_id : (prev?.taskId || ''),
                libraryId: typeof data?.library_id === 'string' ? data.library_id : (prev?.libraryId || ''),
                libraryName: typeof data?.library_name === 'string' ? data.library_name : (prev?.libraryName || ''),
                mode: typeof data?.mode === 'string' ? data.mode : (prev?.mode || scanModeRef.current || ''),
                phase: typeof data?.phase === 'string' ? data.phase : (prev?.phase || 'progress'),
                current: typeof data?.current === 'number'
                    ? data.current
                    : (typeof data?.new_found === 'number' ? data.new_found : (prev?.current || 0)),
                total: typeof data?.total === 'number' ? data.total : (prev?.total || 0),
                message: typeof data?.message === 'string' ? data.message : (prev?.message || ''),
            }));
            if (currentLibRef.current?.id !== libraryId) {
                return;
            }
            updateScanTitle(data, '扫描 ');
        };

        const acceptTerminal = (data: any, fallbackPhase: string): boolean => {
			const { libraryId, taskId } = scanEventIdentity(data);
			if (!libraryId || !taskId || !completeScanTask(scanTaskLifecycleRef.current, data)) {
				return false;
			}
			const previous = scanProgressStore.getLibraryState(libraryId).active;
			scanProgressStore.complete({
				taskId,
				libraryId,
				libraryName: typeof data?.library_name === 'string' ? data.library_name : (previous?.libraryName || ''),
				mode: typeof data?.mode === 'string' ? data.mode : (previous?.mode || ''),
				phase: typeof data?.phase === 'string' ? data.phase : fallbackPhase,
				current: typeof data?.current === 'number' ? data.current : (previous?.current || 0),
				total: typeof data?.total === 'number' ? data.total : (previous?.total || 0),
				message: typeof data?.message === 'string' ? data.message : (previous?.message || ''),
			});
			return true;
        };

        const onScanComplete = (data: any) => {
            if (!acceptTerminal(data, 'completed')) {
                return;
            }
            loadLibraries();
            if (currentLibRef.current?.id !== scanEventIdentity(data).libraryId) {
                return;
            }
            showStatus(`扫描完成：${data?.library_name || ''}`);
            updateScanTitle(data, '完成 ');
            scanStartedAtRef.current = null;
            scanModeRef.current = '';
            scheduleTitleReset();
            lastContentRefreshAtRef.current = Date.now();
            setContentRefreshVersion((prev) => prev + 1);
        };

        const unsubMetadata = EventsOn("media:metadata-updated", (data: any) => {
            const activeLibraryId = currentLibRef.current?.id;
            const eventLibraryId = typeof data?.library_id === 'string' ? data.library_id : '';
            if (activeLibraryId && eventLibraryId && activeLibraryId !== eventLibraryId) {
                return;
            }

            // 扫描 / 刮削时这个事件是连着来的，每刷一次整张网格就重排一次。
            // 扫描期间干脆不刷：scan:completed 收尾时会补一次整表刷新；
            // 详情页那条媒体走 media:state-updated 单条更新，不需要整列刷。
            if (activeLibraryId && scanProgressStore.getSnapshot(activeLibraryId)) {
                return;
            }

            if (metadataRefreshTimerRef.current !== null) {
                window.clearTimeout(metadataRefreshTimerRef.current);
            }
            const sinceLastRefresh = Date.now() - lastContentRefreshAtRef.current;
            const delay = Math.max(
                METADATA_REFRESH_DEBOUNCE_MS,
                METADATA_REFRESH_MIN_INTERVAL_MS - sinceLastRefresh,
            );
            metadataRefreshTimerRef.current = window.setTimeout(() => {
                lastContentRefreshAtRef.current = Date.now();
                setContentRefreshVersion((prev) => prev + 1);
                metadataRefreshTimerRef.current = null;
            }, delay);
        });

        const unsubMediaState = EventsOn("media:state-updated", (data: any) => {
            const update = normalizeMediaStateEvent(data);
            if (!update) {
                return;
            }

            const previous = mediaStateByIDRef.current.get(update.id);
            const current = previous || { id: update.id };
            const next = applyMediaStateUpdate(current, update);
            if (next === current) {
                return;
            }
            const changedFields = getChangedMediaStateFields(previous, next);
            mediaStateByIDRef.current.delete(update.id);
            mediaStateByIDRef.current.set(update.id, next);
            while (mediaStateByIDRef.current.size > 256) {
                const oldestMediaID = mediaStateByIDRef.current.keys().next().value;
                if (!oldestMediaID) {
                    break;
                }
                mediaStateByIDRef.current.delete(oldestMediaID);
            }

            mergeMediaStateCacheEntry(update);
            mergeMediaIntoCachedMediaLists(update, changedFields);
            setListMutation({ type: 'merge', media: update, changedFields });
            setSelectedMedia((prev: any) => (prev?.id === update.id ? applyMediaStateUpdate(prev, update) : prev));
            setLatestMediaStateUpdate(update);
        });

		const unsubOpenBuiltinPlayer = EventsOn("player:open-builtin", (data: any) => {
			const mediaID = typeof data?.media_id === 'string' ? data.media_id.trim() : '';
			if (mediaID) {
				openPlayer(mediaID, data?.file_path || '');
			}
		});

		const unsubPlayerSyncWarning = EventsOn("player:sync-warning", (data: any) => {
			const message = typeof data?.message === 'string' ? data.message.trim() : '';
			showStatus(message || 'PotPlayer 播放已启动，但进度同步不可用', 'error', {
				label: '去设置',
				onClick: () => handleOpenSettings(),
			});
		});

        const onScanFail = (data: any) => {
            if (!acceptTerminal(data, 'failed')) {
                return;
            }
            if (currentLibRef.current?.id !== scanEventIdentity(data).libraryId) {
                return;
            }
            showStatus(`扫描失败：${data?.message || '未知错误'}`, 'error');
            updateScanTitle(data, '失败 ');
            scanStartedAtRef.current = null;
            scanModeRef.current = '';
            scheduleTitleReset();
        };

        const onScanIncomplete = (data: any) => {
            if (!acceptTerminal(data, 'incomplete')) {
                return;
            }
            if (currentLibRef.current?.id !== scanEventIdentity(data).libraryId) {
                return;
            }
            showStatus(`扫描未完成：${data?.message || '目录无法完整访问'}`, 'error');
            updateScanTitle(data, '未完成 ');
            scanStartedAtRef.current = null;
            scanModeRef.current = '';
            scheduleTitleReset();
        };

        const onScanCanceled = (data: any) => {
            if (!acceptTerminal(data, 'canceled')) {
                return;
            }
            if (currentLibRef.current?.id !== scanEventIdentity(data).libraryId) {
                return;
            }
            showStatus('扫描已取消');
            updateScanTitle(data, '已取消 ');
            scanStartedAtRef.current = null;
            scanModeRef.current = '';
            scheduleTitleReset();
        };

        const unsubscribeScanEvents = registerScanEventListeners(
            (event, handler) => EventsOn(event, handler),
            {
                'scan:start': onScanStart,
                'scan:progress': onScanProgress,
                'scan:completed': onScanComplete,
                'scan:failed': onScanFail,
                'scan:incomplete': onScanIncomplete,
                'scan:canceled': onScanCanceled,
            },
        );

        return () => {
            unsubscribeScanEvents();
            unsubMetadata();
            unsubMediaState();
			unsubPlayerSyncWarning();
			unsubOpenBuiltinPlayer();
            if (resetTitleTimerRef.current) {
                window.clearTimeout(resetTitleTimerRef.current);
            }
            if (metadataRefreshTimerRef.current !== null) {
                window.clearTimeout(metadataRefreshTimerRef.current);
            }
            if (statusTimerRef.current !== null) {
                window.clearTimeout(statusTimerRef.current);
            }
            scanModeRef.current = '';
            scanRequestPendingRef.current.clear();
            scanProgressStore.clear();
            clearScanTaskLifecycle(scanTaskLifecycleRef.current);
            setAppTitle(APP_TITLE);
        };
    }, []);

    const handleSearchChange = (keyword: string) => {
        if (shouldReplaceActorFilterOnSearchChange(activeFilter?.type, searchKeyword, keyword)) {
            setActiveFilter(null);
            setFilterReturnContext(null);
            setSelectedMedia(null);
            setView('libs');
        }
        setSearchKeyword(keyword);
    };

    const clearFilter = () => {
        const hadActiveFilter = Boolean(activeFilter);
        setActiveFilter(null);
        setSearchKeyword('');
        setFilterReturnContext(null);
        setSelectedMedia(null);
        if (hadActiveFilter) {
            setView('libs');
        }
    };

    // 详情页面包屑点击媒体库名：回到该媒体库的完整列表，清掉筛选和搜索。
    const backToLibraryFromDetail = () => {
        setActiveFilter(null);
        setSearchKeyword('');
        setFilterReturnContext(null);
        setSelectedMedia(null);
        setView('libs');
    };

    const returnToFilterSource = () => {
        if (!filterReturnContext) {
            return;
        }
        setActiveFilter(filterReturnContext.filter);
        setSearchKeyword(filterReturnContext.searchKeyword);
        setView(filterReturnContext.view);
        setSelectedMedia(filterReturnContext.media);
        setDetailPlayQueue(filterReturnContext.playQueue);
        setFilterReturnContext(null);
    };

    const applyFilter = (
        filter: { type: string; value: string; label: string },
        returnContext?: FilterReturnContext,
        showHeaderLabel = true,
    ) => {
        setActiveFilter({ ...filter, showHeaderLabel });
        setSearchKeyword(filter.label);
        setFilterReturnContext(returnContext || null);
        setSelectedMedia(null);
        setView('libs');
    };

    const applyFilterFromView = (sourceView: ViewName, filter: { type: string; value: string; label: string }) => {
        applyFilter(filter, {
            view: sourceView,
            media: null,
            searchKeyword,
            filter: activeFilter,
        });
    };

    const applyFilterFromDetail = (filter: { type: string; value: string; label: string }) => {
        applyFilter(filter, {
            view,
            media: selectedMedia,
            playQueue: detailPlayQueue,
            searchKeyword,
            filter: activeFilter,
        }, false);
    };

    const handleSelectMedia = useCallback((media: any, queue?: PlayerQueueSource) => {
        setDetailPlayQueue(queue);
        seedMediaDetailCache(media);
        setSelectedMedia(media);
    }, []);

    const openGlobalBackfillDetail = useCallback((mediaID: string) => {
        GetMediaDetail(mediaID)
            .then((media: any) => {
                if (media) handleSelectMedia(media);
            })
            .catch((error: unknown) => showStatus(`无法打开补齐明细：${formatError(error)}`, 'error'));
    }, [handleSelectMedia, showStatus]);

    const openAssistantMedia = useCallback((mediaID: string) => {
        GetMediaDetail(mediaID)
            .then((media: any) => {
                if (media) handleSelectMedia(media);
            })
            .catch((error: unknown) => showStatus(`无法打开影片：${formatError(error)}`, 'error'));
    }, [handleSelectMedia, showStatus]);

    // 详情页"问助手"：片子挂到助手输入框上，关掉详情，切到助手页。
    const askAssistantFromDetail = useCallback((media: any) => {
        askAssistantAbout(media);
        setSelectedMedia(null);
        setView('assistant');
    }, []);

    const handleDetailMediaChange = useCallback((media: any) => {
        seedMediaDetailCache(media);
        setListMutation({ type: 'merge', media });
        setSelectedMedia((prev: any) => {
            if (!prev || prev.id !== media.id) {
                return media;
            }
            return { ...prev, ...media };
        });
    }, []);

    // 网格卡片上的收藏等操作只应更新列表，不能像详情页那样把媒体设为当前选中项。
    const handleListMediaChange = useCallback((media: any) => {
        seedMediaDetailCache(media);
        setListMutation({ type: 'merge', media });
        setSelectedMedia((prev: any) => (prev && prev.id === media.id ? { ...prev, ...media } : prev));
    }, []);

    const handleDetailDelete = useCallback((mediaID: string) => {
        setListMutation({ type: 'remove', mediaId: mediaID });
        setSelectedMedia((prev: any) => (prev?.id === mediaID ? null : prev));
    }, []);

    const resetWorkspaceState = () => {
        setSelectedMedia(null);
        setActiveFilter(null);
        setFilterReturnContext(null);
        setSearchKeyword('');
        // 条件条只描述当前这一页：换页面就得清掉，否则侧栏高亮已经跳走了、
        // 「1 星以上」还挂在上面。切库另有一条 effect 也会清。
        setUserFilter(EMPTY_USER_FILTER);
        setFilterPanelOpen(false);
    };

    const handleSelectLibrary = (lib: any) => {
        setCurrentLib(lib);
        setView('libs');
        resetWorkspaceState();
    };

    const handleOpenSettings = () => {
        resetWorkspaceState();
        setView('settings');
    };

    // 标签管理页只从筛选面板进。这里不能走 resetWorkspaceState——它会把
    // filterReturnContext 一起清掉，返回键就没得回了。
    const handleOpenTagsPage = () => {
        setFilterPanelOpen(false);
        setUserFilter(EMPTY_USER_FILTER);
        setSelectedMedia(null);
        setFilterReturnContext({
            view,
            media: null,
            searchKeyword,
            filter: activeFilter,
        });
        setView('tags');
    };

    const handleSelectView = (nextView: ViewName) => {
        resetWorkspaceState();
        setView(nextView);
    };

    const handleNavigateHome = () => {
        resetWorkspaceState();
        setView('libs');
    };

    const handleLibCreated = async (createdLib: any) => {
        setShowLibModal(false);
        resetWorkspaceState();
        setView('libs');
        if (createdLib) {
            setCurrentLib(createdLib);
        }
        loadLibraries();

        if (createdLib?.id) {
            try {
                await startScanForLibrary(createdLib.id, 'incremental');
            } catch (error) {
                showStatus(`新建媒体库成功，但自动扫描失败：${formatError(error)}`, 'error');
            }
            return;
        }

        showStatus('\u65b0\u5efa\u5a92\u4f53\u5e93\u6210\u529f');
    };
    const handleLibSaved = () => {
        setEditingLib(null);
        loadLibraries();
        showStatus('\u5a92\u4f53\u5e93\u5df2\u4fdd\u5b58');
    };

    const handleLibDeleted = () => {
        setEditingLib(null);
        setCurrentLib(null);
        loadLibraries();
        showStatus('\u5a92\u4f53\u5e93\u5df2\u5220\u9664');
    };

    const handleScanWithMode = async (mode: string) => {
        if (!currentLib) {
            return;
        }
        const libraryId = currentLib.id;
        if (activeScan || scanRequestPendingRef.current.has(libraryId)) {
            return;
        }
        scanRequestPendingRef.current.add(libraryId);
        setScanRequestPendingLibraryID(libraryId);
        try {
            await startScanForLibrary(libraryId, mode);
        } catch (error) {
            showStatus(`扫描启动失败：${formatError(error)}`, 'error');
        } finally {
            scanRequestPendingRef.current.delete(libraryId);
            setScanRequestPendingLibraryID((current) => current === libraryId ? '' : current);
        }
    };
    const handleRandomPlay = async () => {
        if (!currentLib) {
            return;
        }
        try {
            const filename = await PlayRandomLibraryMedia(currentLib.id);
            showStatus(`随机播放：${filename}`, 'play');
        } catch (error) {
            showStatus(`随机播放失败：${formatError(error)}`, 'error');
        }
    };

    // 手动设置头像：导入的图会缩放后存进本地库，原文件之后可以删。
    const handlePickAvatarFile = async (personID: string, name: string) => {
        try {
            const sourcePath = await SelectActorAvatarFile();
            if (!sourcePath) {
                return;
            }
            await SetActorAvatarFromFile(personID, sourcePath);
            showStatus(`已设置「${name}」的头像`);
            setContentRefreshVersion((version) => version + 1);
        } catch (error) {
            showStatus(`设置头像失败：${formatError(error)}`, 'error');
        }
    };

    const handleSubmitAvatarURL = async (imageURL: string) => {
        if (!avatarURLTarget) {
            return;
        }
        setAvatarURLSubmitting(true);
        try {
            await SetActorAvatarFromURL(avatarURLTarget.personID, imageURL);
            showStatus(`已设置「${avatarURLTarget.name}」的头像`);
            setAvatarURLTarget(null);
            setContentRefreshVersion((version) => version + 1);
        } catch (error) {
            showStatus(`设置头像失败：${formatError(error)}`, 'error');
        } finally {
            setAvatarURLSubmitting(false);
        }
    };

    const handleClearAvatar = async (personID: string, name: string) => {
        try {
            await ClearActorAvatar(personID);
            showStatus(`已移除「${name}」的头像`);
            setContentRefreshVersion((version) => version + 1);
        } catch (error) {
            showStatus(`移除头像失败：${formatError(error)}`, 'error');
        }
    };

    // 图源对同一个演员常有多张（不同片商各存一版），换一张就是往后挪一格。
    const handleCycleAvatar = async (personID: string, name: string) => {
        try {
            const result = await CycleActorAvatar(personID);
            showStatus(`已换成「${name}」的第 ${result.index} / ${result.total} 张头像`);
            setContentRefreshVersion((version) => version + 1);
        } catch (error) {
            showStatus(`换头像失败：${formatError(error)}`, 'error');
        }
    };

    // 补全头像是分钟级的联网操作：按钮期间禁用，跑完再刷新一次演员页。
    const handleBackfillAvatars = async () => {
        if (!currentLib || backfillingAvatars) {
            return;
        }
        setBackfillingAvatars(true);
        try {
            const result = await BackfillActorAvatars(currentLib.id);
            const filled = result?.filled || 0;
            const pending = result?.pending || 0;
            if (filled > 0) {
                showStatus(`已补全 ${filled} 张演员头像`);
            } else if (pending === 0) {
                // 打开演员页就会触发后台补全，点按钮时往往已经补完了。
                // 这时候说「没补到」会让人以为失败，其实只是界面还没刷新。
                showStatus('所有演员都已有头像');
            } else {
                // 补不到的多半是图源没收录，顺手把手动入口告诉用户。
                showStatus(`还有 ${pending} 位演员没有头像，可在演员上右键手动设置`);
            }
        } catch (error) {
            showStatus(`补全头像失败：${formatError(error)}`, 'error');
        } finally {
            // 后台补全的成果同样要反映出来，所以补没补到都刷一次。
            setContentRefreshVersion((version) => version + 1);
            setBackfillingAvatars(false);
        }
    };

    const handleSortSelect = (field: string) => {
        const nextField = field as SortField;
        setSortStateByView((prev) => {
            const currentSort = prev[currentSortView];
            if (nextField === currentSort.field) {
                return {
                    ...prev,
                    [currentSortView]: {
                        field: currentSort.field,
                        order: currentSort.order === 'desc' ? 'asc' : 'desc',
                    },
                };
            }

            return {
                ...prev,
                [currentSortView]: {
                    field: nextField,
                    order: 'desc',
                },
            };
        });
    };

    // 演员/类别页有自己的排序（作品数 / 名称），与媒体列表的排序互不影响。
    const handleCategorySortSelect = (field: string) => {
        const nextField = field as CategorySortField;
        setCategorySort((prev) => (
            prev.field === nextField
                ? { field: prev.field, order: prev.order === 'desc' ? 'asc' : 'desc' }
                : { field: nextField, order: 'desc' }
        ));
    };

    const handleCategoryStatsChange = useCallback((stats: CategoryStats) => {
        setCategoryStats((prev) => (
            prev.total === stats.total && prev.withImage === stats.withImage && prev.works === stats.works
                ? prev
                : stats
        ));
    }, []);

    const currentLibraryName = currentLib?.name || '未选择媒体库';
    const baseCount = typeof currentLib?.media_count === 'number' ? currentLib.media_count : mediaCount;
    const headerCount = (view === 'libs' || view === 'watched' || view === 'favorite') ? mediaCount : baseCount;
    const showFilterInHeading = Boolean(activeFilter?.label) && activeFilter?.showHeaderLabel !== false;
    const headerTitle = view === 'settings'
        ? VIEW_LABELS.settings
        : showFilterInHeading
            ? (activeFilter?.label || '')
            : view === 'libs'
                ? currentLibraryName
                : VIEW_LABELS[view];
    // 媒体库概览：部数 · 容量 · 上次扫描。这里的部数永远是库自己的总数，
    // 不随筛选变——筛出几部只在条件条右侧的「→ N 部」说，否则会出现
    // 「0 部 · 23.4 TB · 13 小时前扫描」这种自相矛盾的一行。
    const libraryOverview = [
        `${(baseCount || 0).toLocaleString()} 部`,
        formatLibrarySize(currentLib?.total_size),
        formatLastScanLabel(currentLib?.last_scan),
    ].filter(Boolean).join(' · ');
    const headerStats = view === 'actor'
        ? `${categoryStats.total} 人 · ${categoryStats.withImage} 人有头像 · 覆盖 ${categoryStats.works.toLocaleString()} 部`
        : view === 'genre'
            ? `${categoryStats.total} 个类别`
            : view === 'settings'
                ? 'Navi 3.1 · 配置已同步'
                : view === 'tags'
                    ? `${userTags.length} 个 · 覆盖 ${taggedMediaCount.toLocaleString()} 部`
                    : view === 'assistant'
                        ? '用大白话查片库'
                        : (view === 'libs' && !activeFilter && !searchKeyword.trim())
                        ? libraryOverview
                        : `${(headerCount || 0).toLocaleString()} 部`;
    const topBarBackLabel = view === 'settings' ? '返回媒体库' : getTopBarBackLabel(filterReturnContext, view);
    const topBarBackAction = view === 'settings'
        ? handleNavigateHome
        : filterReturnContext
        ? returnToFilterSource
        : topBarBackLabel
            ? handleNavigateHome
            : undefined;
    const searchEnabled = Boolean(currentLib && SEARCH_INPUT_VIEWS.has(view));
    // 已看 / 收藏 一条都没有时，搜索框没有可搜的目标，整体压暗并禁用。
    const isEmptyListView = (view === 'watched' || view === 'favorite')
        && mediaCount === 0
        && !searchKeyword.trim();
    const showLibraryActions = Boolean(currentLib && view === 'libs');
    const showListActions = Boolean(currentLib && MEDIA_ACTION_VIEWS.has(view));
    const showCategorySort = Boolean(currentLib && (view === 'actor' || view === 'genre'));
    const searchPlaceholder = view === 'actor'
        ? '\u641c\u7d22\u6f14\u5458'
        : view === 'genre'
            ? '\u641c\u7d22\u6807\u7b7e'
            : '\u641c\u7d22\u5a92\u4f53\u3001\u6f14\u5458\u3001\u6807\u7b7e';
    const isDetailOpen = Boolean(selectedMedia);

    const renderWorkspaceContent = () => {
        if (!currentLib && view !== 'settings') {
            return (
                <div className="workspace-empty-state">
                    <div className="workspace-empty-state-inner">
                        <span className="workspace-empty-eyebrow">媒体库</span>
                        <h2>还没有可用的媒体库</h2>
                        <p>先创建一个媒体库，然后即可开始扫描、搜索和浏览你的内容。</p>
                        <button type="button" className="workspace-empty-action" onClick={() => setShowLibModal(true)}>
                            新建媒体库
                        </button>
                    </div>
                </div>
            );
        }

        switch (view) {
            case 'watched':
                return (
                    <MediaGrid
                        libraryId={currentLib.id}
                        keyword={mediaSearchKeyword}
                        sortField={sortField}
                        sortOrder={sortOrder}
                        layoutVersion={layoutVersion}
                        refreshVersion={contentRefreshVersion}
                        filter={{ type: 'watched', value: 'true', label: '已看' }}
                        userFilter={userFilter}
                        onClearUserFilter={() => setUserFilter(EMPTY_USER_FILTER)}
                        onSelectMedia={handleSelectMedia}
                        onCountChange={setMediaCount}
                        onQuickPlayStatus={showStatus}
                        onMediaChange={handleListMediaChange}
                        initialScrollTop={currentGridScrollTop}
                        onScrollPositionChange={handleGridScrollPositionChange}
                        mutation={listMutation}
                    />
                );
            case 'favorite':
                return (
                    <MediaGrid
                        libraryId={currentLib.id}
                        keyword={mediaSearchKeyword}
                        sortField={sortField}
                        sortOrder={sortOrder}
                        layoutVersion={layoutVersion}
                        refreshVersion={contentRefreshVersion}
                        filter={{ type: 'favorite', value: 'true', label: '收藏' }}
                        userFilter={userFilter}
                        onClearUserFilter={() => setUserFilter(EMPTY_USER_FILTER)}
                        onSelectMedia={handleSelectMedia}
                        onCountChange={setMediaCount}
                        onQuickPlayStatus={showStatus}
                        onMediaChange={handleListMediaChange}
                        initialScrollTop={currentGridScrollTop}
                        onScrollPositionChange={handleGridScrollPositionChange}
                        mutation={listMutation}
                    />
                );
            case 'actor':
                return (
                    <CategoryGrid
                        type="actor"
                        libraryId={currentLib.id}
                        keyword={mediaSearchKeyword}
                        refreshVersion={contentRefreshVersion}
                        sortField={categorySort.field}
                        sortOrder={categorySort.order}
                        viewMode={categoryViewMode}
                        fetchFn={GetActorStats}
                        onSelect={(value, label) => applyFilterFromView('actor', { type: 'actor', value, label })}
                        onStatsChange={handleCategoryStatsChange}
                        onCycleAvatar={handleCycleAvatar}
                        onPickAvatarFile={handlePickAvatarFile}
                        onPickAvatarURL={(personID, name) => setAvatarURLTarget({ personID, name })}
                        onClearAvatar={handleClearAvatar}
                    />
                );
            case 'genre':
                return (
                    <CategoryGrid
                        type="genre"
                        libraryId={currentLib.id}
                        keyword={searchKeyword}
                        refreshVersion={contentRefreshVersion}
                        sortField={categorySort.field}
                        sortOrder={categorySort.order}
                        fetchFn={GetGenreStats}
                        onSelect={(value, label) => applyFilterFromView('genre', { type: 'genre', value, label })}
                        onStatsChange={handleCategoryStatsChange}
                    />
                );
            case 'tags':
                return (
                    <TagsPage
                        onStatus={showStatus}
                        onTagsMutated={() => setContentRefreshVersion((version) => version + 1)}
                    />
                );
            case 'settings':
                return <SettingsPage />;
            case 'assistant':
                return <AssistantPage onOpenMedia={openAssistantMedia} onStatus={showStatus} />;
            case 'libs':
            default:
                return (
                    <MediaGrid
                        libraryId={currentLib.id}
                        keyword={searchKeyword}
                        sortField={sortField}
                        sortOrder={sortOrder}
                        layoutVersion={layoutVersion}
                        refreshVersion={contentRefreshVersion}
                        filter={activeFilter}
                        userFilter={userFilter}
                        onClearUserFilter={() => setUserFilter(EMPTY_USER_FILTER)}
                        onSelectMedia={handleSelectMedia}
                        onCountChange={setMediaCount}
                        onQuickPlayStatus={showStatus}
                        onMediaChange={handleListMediaChange}
                        initialScrollTop={currentGridScrollTop}
                        onScrollPositionChange={handleGridScrollPositionChange}
                        mutation={listMutation}
                    />
                );
        }
    };

    return (
        <div className="app-container">
            <div className="window-shell">
                <div className="workspace-shell">
                    <Sidebar
                        appName={APP_TITLE}
                        libraries={libraries}
                        currentLib={currentLib}
                        currentView={view}
                        onSelectLib={handleSelectLibrary}
                        onOpenSettings={handleOpenSettings}
                        onSelectView={handleSelectView}
                        onAddLib={() => setShowLibModal(true)}
                        onEditLib={(lib: any) => setEditingLib(lib)}
                    />

                    <div className="main-content">
                        <TopBar
                            hidden={isDetailOpen}
                            title={headerTitle}
                            stats={headerStats}
                            filterKind={activeFilter ? (FILTER_KIND_LABELS[activeFilter.type] || '筛选') : undefined}
                            filterValue={activeFilter?.label}
                            showSearch={view !== 'settings' && view !== 'tags' && view !== 'assistant'}
                            searchValue={searchKeyword}
                            onSearch={handleSearchChange}
                            searchPlaceholder={searchPlaceholder}
                            searchDisabled={!searchEnabled || isEmptyListView}
                            compactSearch={view === 'actor'}
                            scanDisabled={Boolean(activeScan) || scanRequestPendingLibraryID === currentLib?.id}
                            onScanWithMode={showLibraryActions ? handleScanWithMode : undefined}
                            onRandomPlay={showListActions ? handleRandomPlay : undefined}
                            onSortSelect={
                                showCategorySort
                                    ? handleCategorySortSelect
                                    : showListActions ? handleSortSelect : undefined
                            }
                            onToggleFilterPanel={
                                showFilterButton && currentLib
                                    ? () => setFilterPanelOpen((open) => !open)
                                    : undefined
                            }
                            filterPanelOpen={filterPanelOpen}
                            filterConditionCount={userFilterConditionCount}
                            filterPanel={(
                                <FilterPanel
                                    filter={userFilter}
                                    tags={userTags}
                                    facets={filterFacets}
                                    savedFilters={savedFilters}
                                    onChange={setUserFilter}
                                    onSaveCurrent={handleSaveCurrentFilter}
                                    onApplySaved={(saved) => setUserFilter(saved.filter)}
                                    onDeleteSaved={handleDeleteSavedFilter}
                                    onOpenTagsPage={handleOpenTagsPage}
                                />
                            )}
                            filterConditionBar={
                                showFilterButton && userFilterConditionCount > 0 ? (
                                    <FilterConditionBar
                                        filter={userFilter}
                                        tags={userTags}
                                        total={filterFacets ? filterFacets.total : null}
                                        onChange={setUserFilter}
                                    />
                                ) : null
                            }
                            onBackfillAvatars={currentLib && view === 'actor' ? handleBackfillAvatars : undefined}
                            backfillingAvatars={backfillingAvatars}
                            viewMode={categoryViewMode}
                            onToggleViewMode={
                                currentLib && view === 'actor'
                                    ? () => setCategoryViewMode((mode) => (mode === 'grid' ? 'list' : 'grid'))
                                    : undefined
                            }
                            sortField={showCategorySort ? categorySort.field : sortField}
                            sortOrder={showCategorySort ? categorySort.order : sortOrder}
                            sortOptions={
                                showCategorySort
                                    ? CATEGORY_SORT_OPTIONS
                                    : showListActions ? currentSortOptions : undefined
                            }
                            onBackButtonClick={topBarBackAction}
                            backButtonLabel={topBarBackLabel}
                            onClearFilter={activeFilter || searchKeyword.trim() ? clearFilter : undefined}
                            libraryName={currentLibraryName}
                            libraryPath={currentLib?.path || ''}
                            libraryMediaCount={baseCount || 0}
                        />

                        <FFmpegNotice />

                        <div className="content-region">
                            {renderWorkspaceContent()}
                        </div>

                        {isDetailOpen && (
                            <div className="detail-overlay-shell">
                                <MediaDetail
                                    media={selectedMedia}
                                    playQueue={detailPlayQueue}
                                    mediaStateUpdate={latestMediaStateUpdate}
                                    libraryName={currentLib?.name || ''}
                                    onClose={() => setSelectedMedia(null)}
                                    onStatus={showStatus}
                                    onSelectLibrary={backToLibraryFromDetail}
                                    onSelectMedia={handleSelectMedia}
                                    onSelectFilter={applyFilterFromDetail}
                                    onMediaChange={handleDetailMediaChange}
                                    onMediaDelete={handleDetailDelete}
                                    onAskAssistant={askAssistantFromDetail}
                                />
                            </div>
                        )}
                    </div>
                </div>
            </div>

            {showLibModal && (
                <LibraryModal onClose={() => setShowLibModal(false)} onSuccess={handleLibCreated} />
            )}

            {editingLib && (
                <LibraryEditModal
                    library={editingLib}
                    onClose={() => setEditingLib(null)}
                    onSaved={handleLibSaved}
                    onDeleted={handleLibDeleted}
                />
            )}

            {avatarURLTarget && (
                <ActorAvatarURLModal
                    actorName={avatarURLTarget.name}
                    submitting={avatarURLSubmitting}
                    onSubmit={handleSubmitAvatarURL}
                    onClose={() => setAvatarURLTarget(null)}
                />
            )}

            {globalBackfillToast && selectedMedia?.id !== globalBackfillToast.mediaID && (
                <div className={`backfill-toast app-global ${globalBackfillToast.kind}`} role="status">
                    {globalBackfillToast.kind === 'running'
                        ? <Loader2 size={18} className="navi-spin" />
                        : globalBackfillToast.kind === 'success'
                            ? <Check size={18} />
                            : <X size={18} />}
                    <div className="backfill-toast-copy">
                        <div className="title">{globalBackfillToast.title}</div>
                        <div className="meta">{globalBackfillToast.meta}</div>
                    </div>
                    <button type="button" className="backfill-toast-btn" onClick={() => openGlobalBackfillDetail(globalBackfillToast.mediaID)}>
                        {globalBackfillToast.kind === 'running' ? '明细' : '查看'}
                    </button>
                </div>
            )}

            {statusToast && (
                <div className={`status-toast ${statusToast.kind}`}>
                    {statusToast.kind === 'error'
                        ? <TriangleAlert size={13} />
                        : statusToast.kind === 'play'
                            ? <Play size={13} />
                            : <Info size={13} />}
                    <span className="status-toast-text" title={statusToast.text}>{statusToast.text}</span>
                    {statusToast.action && (
                        <button type="button" className="status-toast-action" onClick={statusToast.action.onClick}>
                            {statusToast.action.label}
                        </button>
                    )}
                </div>
            )}

            {/* 扫描进行中出现提示条时，扫描卡往上顶，而不是被整个藏掉 */}
            <ScanTaskPanel stacked={Boolean(statusToast)} libraryId={currentLib?.id || ''} />

            {playerOpen && <InlinePlayer />}
        </div>
    );
}

export default App;
