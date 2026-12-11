package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"navi-desktop/assistant"
	"navi-desktop/config"
	"navi-desktop/database"
	"navi-desktop/model"
	"navi-desktop/repository"
	"navi-desktop/service"
	"navi-desktop/service/player"
)

// App struct
type App struct {
	ctx                context.Context
	appCancel          context.CancelFunc
	db                 *gorm.DB
	dbManager          *database.Manager
	repos              *repository.Repositories
	cfg                *config.Config
	scanner            *service.ScannerService
	thumbnailWorker    *service.ThumbnailWorker
	artworkCache       *service.ArtworkCache
	logFile            *os.File
	removeMediaCache   func(string) error
	avatarService      *service.GfriendsAvatarService
	avatarStore        *service.ActorAvatarStore
	avatarBackfilling  atomic.Bool
	logger             *zap.SugaredLogger
	remote             *remoteAccessState
	desktop            *desktopIntegration
	eventHub           *service.WSHub
	playback           *player.PlaybackSessionManager
	builtinPlayerMu    sync.Mutex
	builtinPlayer      *builtinPlayer
	scanMu             sync.Mutex
	scanningLib        map[string]bool
	activeScans        map[string]*scanTask
	activeScanIDs      map[string]*scanTask
	lastScanTasks      map[string]ScanTaskInfo
	lastScanFailures   map[string]ScanTaskInfo
	scanWG             sync.WaitGroup
	maintenanceWG      sync.WaitGroup
	postStartupOnce    sync.Once
	startupReady       chan struct{}
	startupReadyOnce   sync.Once
	postStartupDelay   time.Duration
	migrationHook      func()
	maintenanceHook    func(context.Context) error
	shuttingDown       bool
	shutdownOnce       sync.Once
	shutdownTimeout    time.Duration
	mediaStateRevision atomic.Uint64
	resourceMu         sync.Mutex
	resourceTasks      map[string]*MediaResourceBackfillTask
	resourceCancels    map[string]context.CancelFunc
	resourceActive     map[string]string
	resourceLatest     map[string]string
	resourceSlots      chan struct{}
	assistantMu        sync.Mutex
	assistant          *assistant.Session
}

const (
	ScanTaskPending            = "pending"
	ScanTaskRunning            = "running"
	ScanTaskCompleted          = "completed"
	ScanTaskIncomplete         = "incomplete"
	ScanTaskFailed             = "failed"
	ScanTaskCanceled           = "canceled"
	actorRelationRepairSetting = "maintenance.actor_relations.v3"
)

type ScanTaskInfo struct {
	TaskID       string     `json:"task_id"`
	LibraryID    string     `json:"library_id"`
	LibraryName  string     `json:"library_name"`
	Mode         string     `json:"mode"`
	Status       string     `json:"status"`
	FailureStage string     `json:"failure_stage,omitempty"`
	Error        string     `json:"error,omitempty"`
	Retryable    bool       `json:"retryable"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

type scanTask struct {
	info     ScanTaskInfo
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	terminal bool
}

func NewApp() *App {
	app := &App{
		remote:           newRemoteAccessState(),
		scanningLib:      make(map[string]bool),
		activeScans:      make(map[string]*scanTask),
		activeScanIDs:    make(map[string]*scanTask),
		lastScanTasks:    make(map[string]ScanTaskInfo),
		lastScanFailures: make(map[string]ScanTaskInfo),
		startupReady:     make(chan struct{}),
	}
	app.desktop = newDesktopIntegration(app)
	return app
}

const startupReadyTimeout = 15 * time.Second

func (a *App) markStartupReady() {
	if a == nil || a.startupReady == nil {
		return
	}
	a.startupReadyOnce.Do(func() {
		close(a.startupReady)
	})
}

func (a *App) waitForStartup() error {
	if a == nil {
		return errors.New("application is not initialized")
	}
	if a.startupReady == nil {
		return nil
	}

	select {
	case <-a.startupReady:
		return nil
	default:
	}

	timer := time.NewTimer(startupReadyTimeout)
	defer timer.Stop()
	select {
	case <-a.startupReady:
		return nil
	case <-timer.C:
		return fmt.Errorf("application startup did not complete within %s", startupReadyTimeout)
	}
}

func (a *App) reserveArtworkPath(path string) (func(), bool) {
	if a == nil || a.artworkCache == nil || !a.artworkCache.IsCachedPath(path) {
		return func() {}, true
	}
	return a.artworkCache.Reserve(path)
}

func (a *App) tryBeginLibraryScan(libraryID string) bool {
	if a == nil {
		return false
	}
	libraryID = strings.TrimSpace(libraryID)
	if libraryID == "" {
		return false
	}
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	if a.shuttingDown {
		return false
	}
	if a.scanningLib == nil {
		a.scanningLib = make(map[string]bool)
	}
	if a.scanningLib[libraryID] {
		return false
	}
	a.scanningLib[libraryID] = true
	return true
}

func (a *App) finishLibraryScan(libraryID string) {
	if a == nil {
		return
	}
	libraryID = strings.TrimSpace(libraryID)
	if libraryID == "" {
		return
	}
	a.scanMu.Lock()
	delete(a.scanningLib, libraryID)
	a.scanMu.Unlock()
}

func (a *App) startup(ctx context.Context) {
	a.ctx, a.appCancel = context.WithCancel(ctx)

	// 0. 把工作目录钉在 exe 目录上。新写入的路径都走 config.DataPath，
	// 这一步是为了让库里存量的相对路径（旧版本存的 cache/artwork/... 之类）
	// 在从快捷方式启动、系统给的工作目录不是 exe 目录时照样能读到。
	_ = os.Chdir(config.AppDir())
	_ = os.MkdirAll(config.DataPath("logs"), 0o755)

	// 1. 初始化控制台和持久化日志
	l, logFile, logErr := newApplicationLogger(config.DataPath("logs", "navi.log"))
	if logErr != nil {
		l, _ = zap.NewDevelopment()
	}
	a.logger = l.Sugar()
	a.logFile = logFile
	if logErr != nil {
		a.logger.Warnf("open persistent application log failed: %v", logErr)
	}

	// 2. 初始化带版本迁移、备份和连接级 PRAGMA 的 SQLite 持久层。
	databaseOptions := database.DefaultOptions()
	databaseOptions.BackupDir = config.DataPath("backups")
	dbManager, err := database.Open(config.DataPath("navi.db"), databaseOptions)
	if err != nil {
		a.logger.Fatalf("连接或升级数据库失败: %v", err)
	}
	a.dbManager = dbManager
	a.db = dbManager.DB()

	// 3. 构建 Repositories 单例
	a.repos = repository.NewRepositories(a.db)
	if err := a.ensureDesktopUser(); err != nil {
		a.logger.Fatalf("初始化桌面用户失败: %v", err)
	}

	// 4. 注入之前写好的最小化 Shim 层
	cfg := config.NewConfig()
	a.cfg = cfg
	wsHub := service.NewWSHub(a.ctx)
	a.eventHub = wsHub
	a.playback = player.NewPlaybackSessionManager(
		player.NewPotPlayerAdapter(),
		player.NewGormHistoryStore(a.db, desktopUserID),
		playbackEventSink{app: a}, a.logger, player.DefaultManagerOptions(),
	)
	a.artworkCache = service.NewArtworkCache(cfg.Cache.CacheDir, a.logger)
	a.avatarService = service.NewGfriendsAvatarService(service.GfriendsAvatarOptions{
		CacheDir:     cfg.Cache.CacheDir,
		ArtworkCache: a.artworkCache,
		Logger:       a.logger,
	})
	a.avatarStore = service.NewActorAvatarStore(cfg.Cache.CacheDir, a.logger)
	a.adoptLegacyActorAvatars()
	thumbnailSettingsProvider := func() service.ThumbnailSettings {
		settings, err := a.GetDesktopSettings()
		if err != nil || settings == nil {
			return service.DefaultThumbnailSettings()
		}
		return service.ThumbnailSettings{
			Enabled:            settings.EnableVideoThumbnail,
			PreviewCount:       settings.ThumbnailPreviewCount,
			MinDurationSeconds: settings.ThumbnailMinDurationSeconds,
		}
	}

	// 5. 将桌面级组件全部注入核心 Scanner
	gfriendsAvatarEnabled := func() bool {
		settings, err := a.GetDesktopSettings()
		if err != nil || settings == nil {
			return true
		}
		return settings.EnableGfriendsAvatars
	}
	a.scanner = service.NewScannerService(a.repos.Media, a.repos.Series, a.repos.Person, a.repos.MediaPerson, cfg, a.logger)
	a.scanner.SetWSHub(wsHub)
	a.scanner.SetThumbnailSettingsProvider(thumbnailSettingsProvider)
	a.scanner.SetArtworkCache(a.artworkCache)
	a.scanner.SetGfriendsAvatarService(a.avatarService, gfriendsAvatarEnabled)
	thumbSvc := a.scanner.ThumbnailService()
	thumbSvc.SetArtworkCache(a.artworkCache)
	a.thumbnailWorker = service.NewThumbnailWorker(a.repos.Media, thumbSvc, thumbnailSettingsProvider, a.logger, wsHub)
	// a.scanner.SetMatchRuleRepo(a.repos.MatchRule)

	if err := a.regroupAllMediaParts(); err != nil {
		a.logger.Warnf("regroup media parts failed: %v", err)
	}

	a.startPostStartupServices(thumbSvc, thumbnailSettingsProvider)
	a.markStartupReady()

	a.logger.Infof("Application backend started successfully! DB: %s", dbManager.Path())
}

func (a *App) startPostStartupServices(thumbSvc *service.ThumbnailService, thumbnailSettingsProvider func() service.ThumbnailSettings) {
	a.postStartupOnce.Do(func() {
		a.maintenanceWG.Add(1)
		go func() {
			defer a.maintenanceWG.Done()
			defer func() {
				if r := recover(); r != nil && a.logger != nil {
					a.logger.Warnf("post-startup services failed: %v", r)
				}
			}()

			// Let Wails finish creating and painting the WebView before maintenance work starts.
			delay := 500 * time.Millisecond
			if a.postStartupDelay != 0 {
				delay = a.postStartupDelay
			}
			if delay < 0 {
				delay = 0
			}
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-a.ctx.Done():
				return
			case <-timer.C:
			}

			if a.migrationHook != nil {
				a.migrationHook()
			} else {
				a.migrateThumbnailTasksV2(thumbSvc, thumbnailSettingsProvider())
				a.repairMissingActorRelations()
			}
			if a.ctx.Err() != nil {
				return
			}
			if a.scanner != nil {
				resumed, err := a.scanner.ResumeInterruptedMetadataCompletion(a.ctx)
				if err != nil && !errors.Is(err, context.Canceled) {
					a.logger.Warnf("resume interrupted metadata completion failed: %v", err)
				} else if resumed > 0 {
					a.logger.Infof("resumed interrupted metadata completion: queued=%d", resumed)
				}
			}
			if a.ctx.Err() != nil {
				return
			}
			maintenanceStart := time.Now()
			if a.maintenanceHook != nil {
				if err := a.maintenanceHook(a.ctx); err != nil && !errors.Is(err, context.Canceled) {
					a.logger.Warnf("post-startup maintenance failed: %v", err)
				}
			} else if a.artworkCache != nil {
				if err := a.removeOrphanArtwork(a.ctx); err != nil && !errors.Is(err, context.Canceled) {
					a.logger.Warnf("orphan artwork cleanup failed: %v", err)
				}
				if _, err := a.artworkCache.Maintain(a.ctx); err != nil && !errors.Is(err, context.Canceled) {
					a.logger.Warnf("artwork cache maintenance failed: %v", err)
				}
				if err := a.artworkCache.CleanupOldTempsIfDue(a.ctx, 24*time.Hour, 24*time.Hour, 200); err != nil && !errors.Is(err, context.Canceled) {
					a.logger.Warnf("old cache temp cleanup failed: %v", err)
				}
				a.logger.Debugf("delayed cache maintenance completed in %s", time.Since(maintenanceStart))
			}
			if a.thumbnailWorker != nil {
				a.thumbnailWorker.Start()
			}

			if settings, err := a.GetDesktopSettings(); err == nil {
				if err := a.syncDesktopIntegration(settings); err != nil {
					a.logger.Warnf("sync desktop integration failed: %v", err)
				}
				if err := a.syncRemoteServices(settings); err != nil {
					a.logger.Warnf("start remote services failed: %v", err)
				}
			} else {
				a.logger.Warnf("load desktop settings for remote services failed: %v", err)
			}
		}()
	})
}

func (a *App) repairMissingActorRelations() {
	if a == nil || a.scanner == nil || a.repos == nil || a.repos.SystemSetting == nil {
		return
	}
	value, err := a.repos.SystemSetting.Get(actorRelationRepairSetting)
	if err == nil && strings.HasPrefix(value, "completed:") {
		return
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) && a.logger != nil {
		a.logger.Warnf("load actor relation repair state failed: %v", err)
	}

	mergeStats, mergeErr := a.repos.Person.MergeEquivalentPeople()
	if mergeErr != nil {
		if a.logger != nil {
			a.logger.Warnf("merge equivalent people failed: %v", mergeErr)
		}
		return
	}

	stats, repairErr := a.scanner.RepairMissingActorRelations(a.ctx)
	if repairErr != nil {
		if !errors.Is(repairErr, context.Canceled) && a.logger != nil {
			a.logger.Warnf("repair missing actor relations failed: %v", repairErr)
		}
		return
	}
	if a.logger != nil {
		a.logger.Infof("actor relation repair completed: merged_people=%d moved_relations=%d candidates=%d synced=%d skipped=%d failed=%d unavailable=%d",
			mergeStats.PeopleMerged, mergeStats.RelationsMoved, stats.Candidates, stats.Synced, stats.Skipped, stats.Failed, stats.Unavailable)
	}
	if stats.Failed == 0 && stats.Unavailable == 0 {
		state := fmt.Sprintf("completed:%d:%d:%d", mergeStats.PeopleMerged, stats.Candidates, stats.Synced)
		if err := a.repos.SystemSetting.Set(actorRelationRepairSetting, state); err != nil {
			if a.logger != nil {
				a.logger.Warnf("persist actor relation repair state failed: %v", err)
			}
		}
	}
	if (mergeStats.PeopleMerged > 0 || stats.Synced > 0) && a.eventHub != nil {
		a.eventHub.BroadcastEvent(service.EventMediaMetadataUpdated, &service.MediaMetadataEventData{
			MetadataPhase: service.MetadataPhaseFull,
			Message:       "actor relations repaired",
		})
	}
}

func (a *App) migrateThumbnailTasksV2(thumbSvc *service.ThumbnailService, settings service.ThumbnailSettings) {
	if a.db == nil || (a.ctx != nil && a.ctx.Err() != nil) {
		return
	}

	if a.db.Migrator().HasColumn(&model.Media{}, "thumbnail_policy") {
		if err := a.db.Migrator().DropColumn(&model.Media{}, "thumbnail_policy"); err != nil {
			a.logger.Warnf("drop thumbnail_policy column failed: %v", err)
		}
	}

	if settings == (service.ThumbnailSettings{}) {
		settings = service.DefaultThumbnailSettings()
	}
	if thumbSvc == nil {
		thumbSvc = service.NewThumbnailService(a.currentConfig(), a.logger)
	}
	sameMediaPath := func(left string, right string) bool {
		left = strings.TrimSpace(left)
		right = strings.TrimSpace(right)
		if left == "" || right == "" {
			return left == right
		}
		return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
	}

	type migrationStats struct {
		scanned   int64
		updated   int64
		pending   int64
		stale     int64
		generated int64
	}

	var stats migrationStats
	var batch []model.Media
	result := a.db.Model(&model.Media{}).
		Where("media_type = ? AND thumbnail_status = ? AND (thumbnail_fingerprint = '' OR thumbnail_fingerprint IS NULL)",
			"movie", service.ThumbnailStatusNone).
		Order("created_at ASC").
		FindInBatches(&batch, 200, func(tx *gorm.DB, batchNum int) error {
			for i := range batch {
				if a.ctx != nil {
					if err := a.ctx.Err(); err != nil {
						return err
					}
				}
				original := batch[i]
				media := batch[i]
				stats.scanned++

				status, fingerprint, err := service.ResolveThumbnailStateFromDisk(&media, thumbSvc, settings)
				if err != nil && !os.IsNotExist(err) {
					a.logger.Debugf("thumbnail v2 migration inspect failed: media=%s err=%v", media.ID, err)
				}

				if status == original.ThumbnailStatus &&
					strings.TrimSpace(fingerprint) == strings.TrimSpace(original.ThumbnailFingerprint) &&
					sameMediaPath(media.PosterPath, original.PosterPath) &&
					sameMediaPath(media.BackdropPath, original.BackdropPath) {
					continue
				}

				updates := map[string]interface{}{
					"thumbnail_status":      status,
					"thumbnail_fingerprint": fingerprint,
				}
				if !sameMediaPath(media.PosterPath, original.PosterPath) {
					updates["poster_path"] = media.PosterPath
				}
				if !sameMediaPath(media.BackdropPath, original.BackdropPath) {
					updates["backdrop_path"] = media.BackdropPath
				}

				if err := tx.Model(&model.Media{}).Where("id = ?", media.ID).Updates(updates).Error; err != nil {
					return err
				}

				stats.updated++
				switch status {
				case service.ThumbnailStatusPending:
					stats.pending++
				case service.ThumbnailStatusStale:
					stats.stale++
				case service.ThumbnailStatusGenerated:
					stats.generated++
				}
			}
			return nil
		})
	if result.Error != nil {
		if errors.Is(result.Error, context.Canceled) {
			return
		}
		a.logger.Warnf("thumbnail v2 migration failed: %v", result.Error)
		return
	}
	if stats.updated > 0 {
		a.logger.Infof("thumbnail v2 migration reconciled %d/%d media items (pending=%d stale=%d generated=%d)",
			stats.updated, stats.scanned, stats.pending, stats.stale, stats.generated)
	}
}

func (a *App) hydrateLibraryForClient(lib *model.Library) {
	if lib == nil {
		return
	}
	var count int64
	_ = a.db.Model(&model.Media{}).Where("library_id = ?", lib.ID).Count(&count).Error
	lib.MediaCount = int(count)
	var totalSize sql.NullInt64
	_ = a.db.Model(&model.Media{}).Where("library_id = ?", lib.ID).Select("SUM(file_size)").Scan(&totalSize).Error
	if totalSize.Valid {
		lib.TotalSize = totalSize.Int64
	}
	lib.HydratePathConfig()
}

// -----------------------------------------------------
// Wails Bind 导出的暴露核心方法
// -----------------------------------------------------

func (a *App) GetLibraries() ([]model.Library, error) {
	if err := a.waitForStartup(); err != nil {
		return nil, err
	}
	if a.repos == nil {
		return nil, errors.New("application repositories are not initialized")
	}
	if a.db == nil {
		return nil, errors.New("application database is not initialized")
	}
	libs, err := a.repos.Library.List()
	if err != nil {
		return nil, err
	}
	for i := range libs {
		a.hydrateLibraryForClient(&libs[i])
	}
	return libs, nil
}

func (a *App) CreateLibrary(lib *model.Library) (*model.Library, error) {
	if err := lib.ApplyPathConfig(); err != nil {
		return nil, err
	}
	if err := a.repos.Library.Create(lib); err != nil {
		return nil, err
	}
	lib.HydratePathConfig()
	return lib, nil
}

func (a *App) UpdateLibrary(lib *model.Library) error {
	if err := lib.ApplyPathConfig(); err != nil {
		return err
	}
	return a.repos.Library.Update(lib)
}

func normalizeScanMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "overwrite", "delete_update", "incremental":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "incremental"
	}
}

func (a *App) registerScanTask(lib *model.Library, mode string) (*scanTask, error) {
	if a == nil || lib == nil || strings.TrimSpace(lib.ID) == "" {
		return nil, fmt.Errorf("library is required")
	}
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	now := time.Now().UTC()
	task := &scanTask{
		info: ScanTaskInfo{
			TaskID:      uuid.NewString(),
			LibraryID:   lib.ID,
			LibraryName: lib.Name,
			Mode:        mode,
			Status:      ScanTaskPending,
			StartedAt:   now,
		},
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	if a.shuttingDown {
		cancel()
		return nil, fmt.Errorf("application is shutting down")
	}
	if a.scanningLib == nil {
		a.scanningLib = make(map[string]bool)
	}
	if a.scanningLib[lib.ID] {
		activeID := ""
		if active := a.activeScans[lib.ID]; active != nil {
			activeID = active.info.TaskID
		}
		cancel()
		if activeID != "" {
			return nil, fmt.Errorf("library %s is already scanning (task %s)", lib.ID, activeID)
		}
		return nil, fmt.Errorf("library %s is already scanning", lib.ID)
	}
	if a.activeScans == nil {
		a.activeScans = make(map[string]*scanTask)
	}
	if a.activeScanIDs == nil {
		a.activeScanIDs = make(map[string]*scanTask)
	}
	a.scanningLib[lib.ID] = true
	a.activeScans[lib.ID] = task
	a.activeScanIDs[task.info.TaskID] = task
	return task, nil
}

func (a *App) startScanWithOptions(lib *model.Library, task *scanTask, options service.ScanOptions) {
	if settings, err := a.GetDesktopSettings(); err == nil && settings != nil {
		options.UseEverything = settings.UseEverything
		options.EverythingAddr = settings.EverythingAddr
	}
	options.TaskID = task.info.TaskID
	options.Context = task.ctx
	options.SuppressTerminal = true

	a.scanMu.Lock()
	if a.shuttingDown || task.terminal {
		a.scanMu.Unlock()
		a.finishScanTask(lib, task, options, service.OverwriteScanResult{}, context.Canceled)
		return
	}
	a.scanWG.Add(1)
	a.scanMu.Unlock()
	if a.logger != nil {
		a.logger.Infof("scan task started: library=%s task=%s mode=%s roots=%d", lib.ID, task.info.TaskID, options.Mode, len(lib.RootPaths()))
	}
	go a.runScanTask(lib, task, options)
}

func (a *App) runScanTask(lib *model.Library, task *scanTask, options service.ScanOptions) {
	defer a.scanWG.Done()
	var result service.OverwriteScanResult
	var scanErr error
	defer func() {
		if recovered := recover(); recovered != nil {
			scanErr = fmt.Errorf("scan panic: %v", recovered)
			if a.logger != nil {
				a.logger.Errorf("scan panic: library=%s task=%s err=%v", lib.ID, task.info.TaskID, recovered)
			}
		}
		a.finishScanTask(lib, task, options, result, scanErr)
	}()

	a.scanMu.Lock()
	if !task.terminal {
		task.info.Status = ScanTaskRunning
	}
	a.scanMu.Unlock()

	if a.scanner == nil || a.repos == nil {
		scanErr = fmt.Errorf("scanner is unavailable")
		return
	}
	if err := options.Context.Err(); err != nil {
		scanErr = err
		return
	}
	if options.Mode == "overwrite" {
		before, err := a.repos.Media.ListIDAndPathByLibrary(lib.ID)
		if err != nil {
			scanErr = fmt.Errorf("load media before overwrite: %w", err)
			return
		}
		if err := a.repos.Media.DeleteByLibraryID(lib.ID); err != nil {
			scanErr = err
			return
		}
		if err := a.repos.Series.DeleteByLibraryID(lib.ID); err != nil {
			scanErr = err
			return
		}
		for _, record := range before {
			result.DeletedMediaIDs = append(result.DeletedMediaIDs, record.ID)
			if a.artworkCache != nil {
				if err := a.artworkCache.RemoveMedia(record.ID); err != nil {
					result.CacheCleanupWarnings = append(result.CacheCleanupWarnings, err)
				}
			}
		}
	}

	scanResult, err := a.scanner.ScanLibraryWithOptionsResult(lib, options)
	result.Scanned = scanResult.Scanned
	result.TotalTargets = scanResult.TotalTargets
	result.Cleaned = scanResult.Cleaned
	scanErr = err
	if scanErr != nil {
		if a.logger != nil && !errors.Is(scanErr, context.Canceled) {
			a.logger.Errorf("scan error: library=%s task=%s mode=%s err=%v", lib.ID, task.info.TaskID, options.Mode, scanErr)
		}
		return
	}

	result.LastScan = time.Now().UTC().Truncate(time.Second)
	lib.LastScan = &result.LastScan
	if err := a.repos.Library.Update(lib); err != nil {
		scanErr = fmt.Errorf("update library last scan: %w", err)
		return
	}
	for _, warning := range result.CacheCleanupWarnings {
		if a.logger != nil {
			a.logger.Warnf("scan cache cleanup warning: %v", warning)
		}
	}
	a.bumpRecommendationVersion()
	a.clearRecommendationGenres()
}

func (a *App) finishScanTask(lib *model.Library, task *scanTask, options service.ScanOptions, result service.OverwriteScanResult, scanErr error) {
	if a == nil || lib == nil || task == nil {
		return
	}
	status := ScanTaskCompleted
	if errors.Is(scanErr, context.Canceled) {
		status = ScanTaskCanceled
	} else if service.IsScanIncomplete(scanErr) || service.IsScanPartial(scanErr) {
		status = ScanTaskIncomplete
	} else if scanErr != nil {
		status = ScanTaskFailed
	}
	now := time.Now().UTC()

	a.scanMu.Lock()
	if task.terminal {
		a.scanMu.Unlock()
		return
	}
	task.terminal = true
	task.info.Status = status
	task.info.FinishedAt = &now
	task.info.Retryable = status == ScanTaskFailed || status == ScanTaskIncomplete
	if scanErr != nil && status != ScanTaskCanceled {
		task.info.Error = scanErr.Error()
		task.info.FailureStage = scanTaskFailureStage(scanErr)
	}
	delete(a.scanningLib, lib.ID)
	delete(a.activeScans, lib.ID)
	delete(a.activeScanIDs, task.info.TaskID)
	if a.lastScanTasks == nil {
		a.lastScanTasks = make(map[string]ScanTaskInfo)
	}
	a.lastScanTasks[lib.ID] = task.info
	if status == ScanTaskFailed || status == ScanTaskIncomplete {
		if a.lastScanFailures == nil {
			a.lastScanFailures = make(map[string]ScanTaskInfo)
		}
		a.lastScanFailures[lib.ID] = task.info
	} else if status == ScanTaskCompleted || status == ScanTaskCanceled {
		delete(a.lastScanFailures, lib.ID)
	}
	close(task.done)
	shuttingDown := a.shuttingDown
	a.scanMu.Unlock()
	task.cancel()
	if a.logger != nil {
		a.logger.Infof(
			"scan task finished: library=%s task=%s mode=%s status=%s scanned=%d total=%d cleaned=%d duration=%s failure_stage=%s err=%v",
			lib.ID,
			task.info.TaskID,
			options.Mode,
			status,
			result.Scanned,
			result.TotalTargets,
			result.Cleaned,
			now.Sub(task.info.StartedAt).Round(time.Millisecond),
			task.info.FailureStage,
			scanErr,
		)
	}

	if !shuttingDown && a.db != nil {
		if err := a.regroupMediaParts(lib.ID); err != nil && a.logger != nil {
			a.logger.Warnf("regroup media parts failed: library=%s err=%v", lib.ID, err)
		}
	}
	if !shuttingDown && a.scanner != nil {
		a.scanner.BroadcastScanTerminal(lib, options, result.Scanned, result.TotalTargets, result.Cleaned, scanErr)
	}
}

func scanTaskFailureStage(err error) string {
	if err == nil {
		return ""
	}
	if service.IsScanIncomplete(err) {
		return "enumeration"
	}
	if service.IsScanPartial(err) {
		return "database"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "ffprobe"), strings.Contains(message, "probe media"):
		return "ffprobe"
	case strings.Contains(message, "nfo"), strings.Contains(message, "metadata"):
		return "metadata"
	case strings.Contains(message, "strm"):
		return "strm"
	case strings.Contains(message, "transaction"), strings.Contains(message, "database"), strings.Contains(message, "last scan"):
		return "database"
	default:
		return "scan"
	}
}

func (a *App) ScanLibrary(libraryID string) (*ScanTaskInfo, error) {
	return a.ScanLibraryWithMode(libraryID, "incremental")
	/*
		lib, err := a.repos.Library.FindByID(libraryID)
		if err != nil {
			return err
		}
		// 利用本地并行协程进行扫描防卡死
		go func() {
			_, err := a.scanner.ScanLibraryWithOptions(lib, service.ScanOptions{
				Mode:         "incremental",
				Incremental:  true,
				CleanDeleted: false,
			})
			if err != nil {
				a.logger.Errorf("Scan error: %v", err)
				return
			}

			lastScanAt := time.Now().UTC().Truncate(time.Second)
			libPatch := &model.Library{
				ID:       lib.ID,
				LastScan: &lastScanAt,
			}
			if err := a.repos.Library.Update(libPatch); err != nil {
				a.logger.Errorf("update library last_scan failed: %v", err)
			}
		}()
		return nil
	*/
}

type StatsItem struct {
	Name        string `json:"name"`
	Count       int    `json:"count"`
	Image       string `json:"image"`
	FilterValue string `json:"filter_value"`
}

type actorStatsRow struct {
	ID         string
	Name       string
	ProfileURL string
	Count      int
}

const desktopUserID = "desktop_user"

func (a *App) ensureDesktopUser() error {
	if a == nil || a.db == nil {
		return fmt.Errorf("database is not initialized")
	}

	var user model.User
	err := a.db.Unscoped().Where("id = ?", desktopUserID).First(&user).Error
	if err == nil {
		if user.DeletedAt.Valid {
			return a.db.Unscoped().Model(&user).Update("deleted_at", nil).Error
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	return a.db.Create(&model.User{
		ID:       desktopUserID,
		Username: desktopUserID,
		Password: "!",
		Role:     "user",
	}).Error
}

var genreTechnicalPattern = regexp.MustCompile(`^(?i)(\d{3,4}P|4K|8K|UHD|FHD|HD|SD|H264|H265|HEVC|AV1|HDR|60FPS|FPS)$`)
var genreCodePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{2,12}$`)

var allowedShortGenreTokens = map[string]bool{
	"VR": true,
	"3D": true,
}

func collectMediaIDs(mediaItems []model.Media) []string {
	seen := make(map[string]bool, len(mediaItems))
	mediaIDs := make([]string, 0, len(mediaItems))
	for _, item := range mediaItems {
		if item.ID == "" || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		mediaIDs = append(mediaIDs, item.ID)
	}
	return mediaIDs
}

func (a *App) loadMediaStateSets(mediaIDs []string) (map[string]bool, map[string]bool) {
	favoriteSet := make(map[string]bool, len(mediaIDs))
	watchedSet := make(map[string]bool, len(mediaIDs))
	if len(mediaIDs) == 0 {
		return favoriteSet, watchedSet
	}

	var favoriteIDs []string
	if err := a.db.Model(&model.Favorite{}).
		Where("user_id = ? AND media_id IN ?", desktopUserID, mediaIDs).
		Pluck("media_id", &favoriteIDs).Error; err != nil {
		a.logger.Warnf("load favorite states failed: %v", err)
	} else {
		for _, mediaID := range favoriteIDs {
			favoriteSet[mediaID] = true
		}
	}

	var watchedIDs []string
	if err := a.db.Model(&model.WatchHistory{}).
		Where("user_id = ? AND completed = ? AND media_id IN ?", desktopUserID, true, mediaIDs).
		Pluck("media_id", &watchedIDs).Error; err != nil {
		a.logger.Warnf("load watched states failed: %v", err)
	} else {
		for _, mediaID := range watchedIDs {
			watchedSet[mediaID] = true
		}
	}

	return favoriteSet, watchedSet
}

func (a *App) hydrateMediaState(media *model.Media) {
	if media == nil || media.ID == "" {
		return
	}
	favoriteSet, watchedSet := a.loadMediaStateSets([]string{media.ID})
	ratingSet, tagSet := a.loadMediaUserSets([]string{media.ID})
	media.IsFavorite = favoriteSet[media.ID]
	media.IsWatched = watchedSet[media.ID]
	media.MyRating = ratingSet[media.ID]
	media.MyTags = emptyTagsIfNil(tagSet[media.ID])
	a.hydrateMediaProgress(media)
}

func (a *App) hydrateMediaSliceStates(mediaItems []model.Media) {
	mediaIDs := collectMediaIDs(mediaItems)
	favoriteSet, watchedSet := a.loadMediaStateSets(mediaIDs)
	ratingSet, tagSet := a.loadMediaUserSets(mediaIDs)
	for i := range mediaItems {
		mediaItems[i].IsFavorite = favoriteSet[mediaItems[i].ID]
		mediaItems[i].IsWatched = watchedSet[mediaItems[i].ID]
		mediaItems[i].MyRating = ratingSet[mediaItems[i].ID]
		mediaItems[i].MyTags = emptyTagsIfNil(tagSet[mediaItems[i].ID])
	}
	a.hydrateMediaSliceProgress(mediaItems)
}

func (a *App) hydrateMediaProgress(media *model.Media) {
	if media == nil || media.ID == "" {
		return
	}
	var history model.WatchHistory
	if err := a.db.Where("user_id = ? AND media_id = ?", desktopUserID, media.ID).First(&history).Error; err != nil {
		return
	}
	applyMediaProgress(media, history)
}

func (a *App) hydrateMediaSliceProgress(mediaItems []model.Media) {
	ids := collectMediaIDs(mediaItems)
	if len(ids) == 0 {
		return
	}
	var histories []model.WatchHistory
	if err := a.db.Where("user_id = ? AND media_id IN ?", desktopUserID, ids).Find(&histories).Error; err != nil {
		a.logger.Warnf("load playback progress failed: %v", err)
		return
	}
	byMedia := make(map[string]model.WatchHistory, len(histories))
	for _, history := range histories {
		byMedia[history.MediaID] = history
	}
	for i := range mediaItems {
		if history, ok := byMedia[mediaItems[i].ID]; ok {
			applyMediaProgress(&mediaItems[i], history)
		}
	}
}

func applyMediaProgress(media *model.Media, history model.WatchHistory) {
	media.WatchPosition = history.Position
	media.WatchDuration = history.Duration
	if history.Duration > 0 {
		media.ProgressPercent = history.Position / history.Duration * 100
	}
	updatedAt := history.UpdatedAt
	media.LastWatchedAt = &updatedAt
}

type mediaActorSearchRow struct {
	MediaID  string
	Name     string
	OrigName string
}

func (a *App) loadMediaActorTextMap(mediaIDs []string) map[string]string {
	actorTextByMediaID := make(map[string]string, len(mediaIDs))
	if len(mediaIDs) == 0 {
		return actorTextByMediaID
	}

	var rows []mediaActorSearchRow
	if err := a.db.Table("media_people").
		Select("media_people.media_id, people.name, people.orig_name").
		Joins("JOIN people ON people.id = media_people.person_id").
		Where("media_people.role = ? AND media_people.media_id IN ?", "actor", mediaIDs).
		Order("media_people.media_id ASC").
		Order("CASE WHEN media_people.sort_order <= 0 THEN 9999 ELSE media_people.sort_order END ASC").
		Order("media_people.created_at ASC").
		Scan(&rows).Error; err != nil {
		a.logger.Warnf("load media actor texts failed: %v", err)
		return actorTextByMediaID
	}

	namesByMediaID := make(map[string][]string, len(mediaIDs))
	seenByMediaID := make(map[string]map[string]bool, len(mediaIDs))
	for _, row := range rows {
		name := normalizeActorName(row.Name)
		if name == "" {
			name = normalizeActorName(row.OrigName)
		}
		key := actorKey(name)
		if key == "" {
			continue
		}

		seenNames := seenByMediaID[row.MediaID]
		if seenNames == nil {
			seenNames = make(map[string]bool)
			seenByMediaID[row.MediaID] = seenNames
		}
		if seenNames[key] {
			continue
		}

		seenNames[key] = true
		namesByMediaID[row.MediaID] = append(namesByMediaID[row.MediaID], name)
	}

	for mediaID, names := range namesByMediaID {
		if len(names) == 0 {
			continue
		}
		actorTextByMediaID[mediaID] = strings.Join(names, ", ")
	}

	return actorTextByMediaID
}

func buildMediaSearchText(media *model.Media, actorText string) string {
	if media == nil {
		return ""
	}

	parts := []string{
		media.Title,
		media.OrigTitle,
		media.Code,
		media.Maker,
		media.Label,
		media.Studio,
		media.Genres,
		media.ReleaseDateNormalized,
		media.FilePath,
		actorText,
	}

	if media.Year > 0 {
		parts = append(parts, fmt.Sprintf("%d", media.Year))
	}

	var builder strings.Builder
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteString("\n")
		}
		builder.WriteString(part)
	}

	return builder.String()
}

func (a *App) hydrateMediaSearchText(media *model.Media) {
	if media == nil {
		return
	}
	media.SearchText = buildMediaSearchText(media, media.Actor)
}

func (a *App) hydrateMediaSliceSearchText(mediaItems []model.Media) {
	actorTextByMediaID := a.loadMediaActorTextMap(collectMediaIDs(mediaItems))
	for i := range mediaItems {
		if mediaItems[i].Actor == "" {
			mediaItems[i].Actor = actorTextByMediaID[mediaItems[i].ID]
		}
		mediaItems[i].SearchText = buildMediaSearchText(&mediaItems[i], mediaItems[i].Actor)
	}
}

func (a *App) buildLibraryActorKeySet(libraryID string) map[string]bool {
	var names []string
	actorKeys := make(map[string]bool)
	err := a.db.Table("people").
		Distinct("people.name").
		Joins("JOIN media_people ON media_people.person_id = people.id").
		Joins("JOIN media ON media.id = media_people.media_id").
		Where("media.library_id = ? AND media_people.role = ?", libraryID, "actor").
		Pluck("people.name", &names).Error
	if err != nil {
		a.logger.Warnf("load actor names for genre stats failed: %v", err)
		return actorKeys
	}

	for _, name := range names {
		if key := actorKey(normalizeActorName(name)); key != "" {
			actorKeys[key] = true
		}
	}
	return actorKeys
}

func normalizeGenreName(token string) string {
	token = strings.TrimSpace(token)
	token = strings.Trim(token, "/|")
	return strings.TrimSpace(token)
}

func isBrowsableGenre(token string, actorKeys map[string]bool) bool {
	token = normalizeGenreName(token)
	if token == "" {
		return false
	}
	if strings.Contains(token, ":") || strings.Contains(token, "：") {
		return false
	}
	if genreTechnicalPattern.MatchString(strings.ToUpper(token)) {
		return false
	}
	if genreCodePattern.MatchString(token) && !allowedShortGenreTokens[strings.ToUpper(token)] {
		return false
	}

	if actorKey := actorKey(normalizeActorName(token)); actorKey != "" && actorKeys[actorKey] {
		return false
	}
	return true
}

// buildMediaQuery 组装媒体列表的检索条件（库 / 关键词 / 统计过滤 / 排序用的 JOIN），
// 不含排序、分页和用户条件，供 GetMediaListFiltered 和 GetFilterFacets 共用。
func (a *App) buildMediaQuery(libraryID, sortBy, keyword, filterType, filterValue string) *gorm.DB {
	// 扩展原生后端的检索逻辑，增加分类过滤支持
	query := a.db.Model(&model.Media{})
	if sortBy == "last_watched" {
		lastWatchSubQuery := a.db.Table("watch_histories").
			Select("media_id, MAX(updated_at) as last_watched_at").
			Where("user_id = ?", desktopUserID).
			Group("media_id")
		query = query.Joins("LEFT JOIN (?) AS last_watch ON last_watch.media_id = media.id", lastWatchSubQuery)
	}
	if sortBy == "favorite_at" {
		favoriteSubQuery := a.db.Table("favorites").
			Select("media_id, MAX(created_at) as favorite_at").
			Where("user_id = ?", desktopUserID).
			Group("media_id")
		query = query.Joins("LEFT JOIN (?) AS favorite_sort ON favorite_sort.media_id = media.id", favoriteSubQuery)
	}
	if sortBy == "my_rating" || sortBy == "rated_at" {
		myRatingSubQuery := a.db.Table("media_ratings").
			Select("media_id, score, updated_at AS rated_at").
			Where("user_id = ?", desktopUserID)
		query = query.Joins("LEFT JOIN (?) AS my_rating_sort ON my_rating_sort.media_id = media.id", myRatingSubQuery)
	}
	if libraryID != "" {
		query = query.Where("library_id = ?", libraryID)
	}
	query = query.Where(hiddenMediaPartCondition)
	applyKeyword := true
	if filterType == "actor" && strings.TrimSpace(keyword) != "" {
		actorName := filterValue
		var person model.Person
		if err := a.db.First(&person, "id = ?", filterValue).Error; err == nil {
			actorName = person.Name
		}
		applyKeyword = model.NormalizeMediaSearchText(keyword) != model.NormalizeMediaSearchText(actorName)
	}
	if applyKeyword {
		for _, token := range model.TokenizeMediaSearchQuery(keyword) {
			keywordLike := "%" + token + "%"
			if model.ContainsHan(token) {
				// 拼音两列都是纯 ASCII，汉字 token 查了也命中不了
				query = query.Where("media.search_text LIKE ?", keywordLike)
				continue
			}
			// 纯数字 token 在 search_text 里也只认单元开头，理由和拼音列一样：
			// 做任意位置子串的话，"025" 会撞进发行日期的 "2025"，一搜就是整个库。
			// 拼音两列全是字母，数字 token 查了也白查。
			if model.IsDigitsOnly(token) {
				query = query.Where(
					"(media.search_text LIKE ? OR media.search_text LIKE ?)",
					token+"%", "% "+token+"%",
				)
				continue
			}
			// 拼音和首字母只认单元开头。做任意位置子串的话，"ai" 会在
			// bai/cai/dai… 里处处命中，一搜就是整个库。
			conditions := "media.search_text LIKE ? OR media.search_pinyin LIKE ? OR media.search_pinyin LIKE ?"
			args := []interface{}{keywordLike, token + "%", "% " + token + "%"}
			if len(token) >= 2 {
				conditions += " OR media.search_initials LIKE ? OR media.search_initials LIKE ?"
				args = append(args, token+"%", "% "+token+"%")
			}
			query = query.Where("("+conditions+")", args...)
		}
	}

	// 处理 4 种统计过滤
	switch filterType {
	case "directory":
		query = query.Where("file_path LIKE ?", filterValue+"%")
	case "actor":
		actorNames := model.EquivalentPersonNames(filterValue)
		actorMatch := a.db.Table("media_people").
			Select("media_id").
			Joins("JOIN people ON people.id = media_people.person_id").
			Where("media_people.person_id = ? OR people.name IN ?", filterValue, actorNames)
		query = query.Where("id IN (?)", actorMatch)
	case "genre", "tag":
		query = query.Where("genres LIKE ?", "%"+filterValue+"%")
	case "series":
		query = query.Where("series_id = ?", filterValue)
	case "media_type":
		query = query.Where("media_type = ?", filterValue)
	case "watched":
		// 使用 watch_histories 表关联：desktop_user 且 completed 为真
		query = query.Joins("JOIN watch_histories ON watch_histories.media_id = media.id").
			Where("watch_histories.user_id = ? AND watch_histories.completed = ?", desktopUserID, true)
	case "unwatched":
		watchedMatch := a.db.Table("watch_histories").
			Select("media_id").
			Where("user_id = ? AND completed = ?", desktopUserID, true)
		query = query.Where("media.id NOT IN (?)", watchedMatch)
	case "favorite":
		favoriteMatch := a.db.Table("favorites").
			Select("media_id").
			Where("user_id = ?", desktopUserID)
		if strings.EqualFold(filterValue, "false") {
			query = query.Where("media.id NOT IN (?)", favoriteMatch)
		} else {
			query = query.Where("media.id IN (?)", favoriteMatch)
		}
	}

	return query
}

func (a *App) GetMediaList(libraryID string, page, size int, sortBy, sortOrder, keyword string, filterType, filterValue string) (interface{}, error) {
	return a.GetMediaListFiltered(libraryID, page, size, sortBy, sortOrder, keyword, filterType, filterValue, UserFilter{})
}

// GetMediaListFiltered 与 GetMediaList 相同，额外叠加「我的评分 / 我的标签」条件。
// 用户条件和 keyword、filterType 是叠加关系：先筛出范围，再在范围内搜索。
func (a *App) GetMediaListFiltered(libraryID string, page, size int, sortBy, sortOrder, keyword string, filterType, filterValue string, uf UserFilter) (interface{}, error) {
	if err := a.waitForStartup(); err != nil {
		return nil, err
	}
	if a.db == nil {
		return nil, errors.New("application database is not initialized")
	}
	query := a.buildMediaQuery(libraryID, sortBy, keyword, filterType, filterValue)
	query = a.applyUserFilter(query, uf)

	if size <= 0 {
		size = 120
	}
	if size > 200 {
		size = 200
	}
	if page < 1 {
		page = 1
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, err
	}
	if total > 0 {
		lastPage := int((total + int64(size) - 1) / int64(size))
		if page > lastPage {
			page = lastPage
		}
	}

	var media []model.Media
	// 简单的排序处理
	if sortBy == "created_at" || sortBy == "added_at" || sortBy == "" {
		a.backfillMediaFileCreatedAt(libraryID)
	}

	orderedQuery := query.Order(mediaListOrderClause(sortBy, sortOrder)).Order("media.id ASC").Offset((page - 1) * size).Limit(size)

	err := orderedQuery.Find(&media).Error
	if err == nil {
		a.hydrateMediaSliceStates(media)
		a.hydrateMediaSliceSearchText(media)
	}
	return map[string]interface{}{
		"items":     media,
		"total":     total,
		"page":      page,
		"page_size": size,
	}, err
}

// GetMediaListIDs 返回与 GetMediaListFiltered 相同条件、相同顺序的全部影片 ID，
// 内置播放器用它跨分页切上一部 / 下一部。
func (a *App) GetMediaListIDs(libraryID string, sortBy, sortOrder, keyword string, filterType, filterValue string, uf UserFilter) ([]string, error) {
	if err := a.waitForStartup(); err != nil {
		return nil, err
	}
	if a.db == nil {
		return nil, errors.New("application database is not initialized")
	}
	query := a.applyUserFilter(a.buildMediaQuery(libraryID, sortBy, keyword, filterType, filterValue), uf)
	ids := []string{}
	err := query.Order(mediaListOrderClause(sortBy, sortOrder)).Order("media.id ASC").Pluck("media.id", &ids).Error
	return ids, err
}

func mediaListOrderClause(sortBy, sortOrder string) string {
	sortField := "COALESCE(media.library_added_at, media.file_created_at, media.file_mod_time, media.created_at)"
	switch sortBy {
	case "release_date":
		sortField = "CASE WHEN media.release_date_normalized != '' THEN media.release_date_normalized ELSE printf('%04d-01-01', media.year) END"
	case "video_codec":
		sortField = "LOWER(media.video_codec)"
	case "last_watched":
		sortField = "COALESCE(last_watch.last_watched_at, '')"
	case "favorite_at":
		sortField = "COALESCE(favorite_sort.favorite_at, '')"
	case "rating":
		sortField = "media.rating"
	case "my_rating":
		// SQLite 没有 NULLS LAST，未评分统一按 0 排到末尾
		sortField = "COALESCE(my_rating_sort.score, 0)"
	case "rated_at":
		sortField = "COALESCE(my_rating_sort.rated_at, '')"
	case "created_at", "added_at", "":
		sortField = "COALESCE(media.library_added_at, media.file_created_at, media.file_mod_time, media.created_at)"
	default:
		sortField = "COALESCE(media.library_added_at, media.file_created_at, media.file_mod_time, media.created_at)"
	}

	dir := "DESC"
	if strings.ToLower(sortOrder) == "asc" {
		dir = "ASC"
	}
	return sortField + " " + dir
}

type mediaFileTimeBackfillRow struct {
	ID            string
	FilePath      string
	FileModTime   *time.Time
	FileCreatedAt *time.Time
}

func (a *App) backfillMediaFileCreatedAt(libraryID string) {
	query := a.db.Model(&model.Media{}).
		Select("id, file_path, file_mod_time, file_created_at").
		Where("file_created_at IS NULL")
	if libraryID != "" {
		query = query.Where("library_id = ?", libraryID)
	}

	var rows []mediaFileTimeBackfillRow
	if err := query.Find(&rows).Error; err != nil || len(rows) == 0 {
		return
	}

	for _, row := range rows {
		var fileCreatedAt *time.Time

		if info, err := os.Stat(row.FilePath); err == nil && !info.IsDir() {
			fileCreatedAt = service.ResolveFileCreatedTime(info)
		}

		if (fileCreatedAt == nil || fileCreatedAt.IsZero()) && row.FileModTime != nil && !row.FileModTime.IsZero() {
			fallback := row.FileModTime.UTC().Truncate(time.Second)
			fileCreatedAt = &fallback
		}

		if fileCreatedAt == nil || fileCreatedAt.IsZero() {
			continue
		}

		_ = a.db.Model(&model.Media{}).
			Where("id = ?", row.ID).
			Update("file_created_at", fileCreatedAt).
			Error
	}
}

// GetDirectoryStats 获取目录聚合统计
func (a *App) GetDirectoryStats(libraryID string) ([]StatsItem, error) {
	var filePaths []string
	err := a.db.Model(&model.Media{}).Where("library_id = ?", libraryID).Pluck("file_path", &filePaths).Error
	if err != nil {
		return nil, err
	}

	counts := make(map[string]int)
	for _, p := range filePaths {
		dir := filepath.ToSlash(filepath.Dir(p))
		counts[dir]++
	}

	var results []StatsItem
	for dir, count := range counts {
		results = append(results, StatsItem{
			Name:        filepath.Base(dir),
			Count:       count,
			FilterValue: dir,
		})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Count > results[j].Count })
	return results, nil
}

func (a *App) actorStatsRows(libraryID string) ([]actorStatsRow, error) {
	var rows []actorStatsRow
	err := a.db.Raw(`
		SELECT p.id, p.name, p.profile_url, COUNT(mp.media_id) as count
		FROM people p
		JOIN media_people mp ON p.id = mp.person_id
		JOIN media m ON mp.media_id = m.id
		WHERE m.library_id = ? AND mp.role = 'actor'
		GROUP BY p.id, p.name, p.profile_url
		ORDER BY count DESC, p.name ASC
	`, libraryID).Scan(&rows).Error
	return rows, err
}

// GetActorStats 获取演员聚合统计
func (a *App) GetActorStats(libraryID string) ([]StatsItem, error) {
	rawResults, err := a.actorStatsRows(libraryID)
	if err != nil {
		return nil, err
	}
	if a.gfriendsAvatarsEnabled() {
		a.startActorAvatarBackfill(rawResults)
	}

	var results []StatsItem
	for _, r := range rawResults {
		results = append(results, StatsItem{
			Name:        r.Name,
			Count:       r.Count,
			Image:       r.ProfileURL,
			FilterValue: r.ID,
		})
	}
	return results, nil
}

func (a *App) gfriendsAvatarsEnabled() bool {
	if a == nil || a.avatarService == nil {
		return false
	}
	settings, err := a.GetDesktopSettings()
	if err != nil || settings == nil {
		return true
	}
	return settings.EnableGfriendsAvatars
}

// startActorAvatarBackfill downloads the avatars this page is missing without
// making the page wait for them: every avatar is a network round trip, and one
// slow or rate-limited source would otherwise stall the whole actor list. The
// downloads persist to the artwork cache and people.profile_url, so the next
// visit renders them from disk.
func (a *App) startActorAvatarBackfill(rows []actorStatsRow) {
	if a == nil || a.avatarService == nil || a.db == nil {
		return
	}
	pending := actorRowsMissingAvatar(rows)
	if len(pending) == 0 {
		return
	}
	// Reopening the page while a run is in flight must not start a second one.
	if !a.avatarBackfilling.CompareAndSwap(false, true) {
		return
	}
	a.maintenanceWG.Add(1)
	go func() {
		defer a.maintenanceWG.Done()
		defer a.avatarBackfilling.Store(false)
		a.backfillActorStatsAvatars(pending)
	}()
}

// actorAvatarBackfillBudget bounds one run so the button reports back in a
// predictable time instead of grinding through a throttled source.
const actorAvatarBackfillBudget = 3 * time.Minute

// isPlaceholderActorName reports the stand-in an NFO leaves when it names no
// actor. There is no person behind it, so no run should spend a request on it.
func isPlaceholderActorName(name string) bool {
	return model.NormalizeChineseVariants(strings.TrimSpace(name)) == "未知演员"
}

func actorRowsMissingAvatar(rows []actorStatsRow) []actorStatsRow {
	pending := make([]actorStatsRow, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.ProfileURL) == "" && !isPlaceholderActorName(row.Name) {
			pending = append(pending, row)
		}
	}
	return pending
}

// BackfillActorAvatars fills the missing avatars now and waits for the result,
// so the actor page can report what it fetched. Clicking the button is a
// deliberate retry, so the cooldown on earlier failures is cleared first.
// ActorAvatarBackfillResult 让界面能区分两种「一张都没补到」：没人缺头像
// （后台补全已经补完，界面只是还没刷新），和缺了但图源没收录。
type ActorAvatarBackfillResult struct {
	Filled  int `json:"filled"`
	Pending int `json:"pending"`
}

func (a *App) BackfillActorAvatars(libraryID string) (*ActorAvatarBackfillResult, error) {
	if a == nil || a.avatarService == nil || a.db == nil {
		return nil, fmt.Errorf("演员头像服务不可用")
	}
	if !a.gfriendsAvatarsEnabled() {
		return nil, fmt.Errorf("gfriends 演员头像已在设置中关闭")
	}
	rows, err := a.actorStatsRows(libraryID)
	if err != nil {
		return nil, err
	}
	pending := actorRowsMissingAvatar(rows)
	result := &ActorAvatarBackfillResult{Pending: len(pending)}
	if len(pending) == 0 {
		return result, nil
	}
	if !a.avatarBackfilling.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("头像补全正在进行中")
	}
	defer a.avatarBackfilling.Store(false)

	a.avatarService.ResetDownloadFailures()
	result.Filled = a.backfillActorStatsAvatars(pending)
	return result, nil
}

// SelectActorAvatarFile asks the user for an image file to import.
func (a *App) SelectActorAvatarFile() (string, error) {
	return wailsRuntime.OpenFileDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title: "选择演员头像",
		Filters: []wailsRuntime.FileFilter{
			{DisplayName: "图片 (*.jpg;*.jpeg;*.png;*.webp;*.bmp)", Pattern: "*.jpg;*.jpeg;*.png;*.webp;*.bmp"},
			{DisplayName: "所有文件 (*.*)", Pattern: "*.*"},
		},
	})
}

// SetActorAvatarFromFile imports a local image as an actor's avatar. The stored
// copy belongs to the library, so the imported file can be deleted afterwards.
func (a *App) SetActorAvatarFromFile(personID, sourcePath string) (string, error) {
	return a.applyActorAvatar(personID, func(actorName string) (string, error) {
		return a.avatarStore.ImportFile(actorName, sourcePath)
	})
}

// SetActorAvatarFromURL imports an image address, for the actors no avatar index
// covers.
func (a *App) SetActorAvatarFromURL(personID, imageURL string) (string, error) {
	return a.applyActorAvatar(personID, func(actorName string) (string, error) {
		return a.avatarStore.ImportURL(actorName, imageURL)
	})
}

func (a *App) applyActorAvatar(personID string, importAvatar func(actorName string) (string, error)) (string, error) {
	if a == nil || a.avatarStore == nil || a.db == nil {
		return "", fmt.Errorf("演员头像存储不可用")
	}
	if strings.TrimSpace(personID) == "" {
		return "", fmt.Errorf("演员标识为空")
	}
	var person model.Person
	if err := a.db.First(&person, "id = ?", personID).Error; err != nil {
		return "", err
	}
	storedPath, err := importAvatar(person.Name)
	if err != nil {
		return "", err
	}
	if err := a.db.Model(&model.Person{}).
		Where("id = ?", personID).
		Updates(map[string]any{"profile_url": storedPath, "avatar_source": ""}).Error; err != nil {
		return "", err
	}
	return storedPath, nil
}

// ActorAvatarCycleResult 告诉界面换到了第几张、一共几张。
type ActorAvatarCycleResult struct {
	ProfileURL string `json:"profile_url"`
	Index      int    `json:"index"`
	Total      int    `json:"total"`
}

// CycleActorAvatar 换用图源里这个演员的下一张头像。
//
// 图源对同一个演员常有多张（不同片商各存一版），但索引只留了一张，所以「移除
// 再补全」拿回来的永远是同一张。这里按需列出全部候选，记住当前停在哪一张，
// 每调一次前进一张，转完一圈回到第一张。
func (a *App) CycleActorAvatar(personID string) (*ActorAvatarCycleResult, error) {
	if a == nil || a.avatarService == nil || a.artworkCache == nil || a.db == nil {
		return nil, fmt.Errorf("演员头像服务不可用")
	}
	if strings.TrimSpace(personID) == "" {
		return nil, fmt.Errorf("演员标识为空")
	}

	var person model.Person
	if err := a.db.First(&person, "id = ?", personID).Error; err != nil {
		return nil, err
	}

	candidates, err := a.avatarService.ListCandidates(person.Name)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("图源里没有收录「%s」的头像", person.Name)
	}
	if len(candidates) == 1 {
		return nil, fmt.Errorf("图源里「%s」只有一张头像", person.Name)
	}

	next := 0
	for index, candidate := range candidates {
		if candidate.CandidateKey() == person.AvatarSource {
			next = (index + 1) % len(candidates)
			break
		}
	}

	data, err := a.avatarService.FetchCandidate(candidates[next])
	if err != nil {
		return nil, fmt.Errorf("下载头像失败：%w", err)
	}
	cachedPath, err := a.artworkCache.CacheActorImage(person.ID, person.Name, data)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cachedPath) == "" {
		return nil, fmt.Errorf("头像缓存失败")
	}

	if err := a.db.Model(&model.Person{}).
		Where("id = ?", personID).
		Updates(map[string]any{
			"profile_url":   cachedPath,
			"avatar_source": candidates[next].CandidateKey(),
		}).Error; err != nil {
		return nil, err
	}

	return &ActorAvatarCycleResult{
		ProfileURL: cachedPath,
		Index:      next + 1,
		Total:      len(candidates),
	}, nil
}

// ClearActorAvatar drops an actor's avatar so the grid falls back to the initial
// and the next backfill may look for it again.
func (a *App) ClearActorAvatar(personID string) error {
	if a == nil || a.db == nil {
		return fmt.Errorf("演员头像存储不可用")
	}
	if strings.TrimSpace(personID) == "" {
		return fmt.Errorf("演员标识为空")
	}

	var person model.Person
	if err := a.db.First(&person, "id = ?", personID).Error; err != nil {
		return err
	}
	// Only imported avatars are deleted: a fetched one lives in the artwork
	// cache, which manages its own files.
	if a.avatarStore.Owns(person.ProfileURL) {
		if err := a.avatarStore.Remove(person.Name); err != nil {
			return err
		}
	}
	return a.db.Model(&model.Person{}).Where("id = ?", personID).
		Updates(map[string]any{"profile_url": "", "avatar_source": ""}).Error
}

// restoreOrFetchActorAvatar prefers an avatar the user imported. An overwrite
// rescan drops the people rows, so after one the imported avatars are the only
// ones that cannot be fetched again — they get reattached here, offline, before
// any request goes out.
func (a *App) restoreOrFetchActorAvatar(person *model.Person) (bool, error) {
	if stored := a.avatarStore.Lookup(person.Name); stored != "" {
		if strings.EqualFold(filepath.Clean(stored), filepath.Clean(person.ProfileURL)) {
			return false, nil
		}
		person.ProfileURL = stored
		return true, nil
	}
	return a.avatarService.EnsureActorAvatar(person)
}

// adoptLegacyActorAvatars moves avatars imported under a person id onto the
// actor's name, the key that survives a rescan.
func (a *App) adoptLegacyActorAvatars() {
	if a == nil || a.avatarStore == nil || a.db == nil {
		return
	}
	var people []model.Person
	if err := a.db.Where("profile_url LIKE ?", "%actors%").Find(&people).Error; err != nil {
		return
	}
	for _, person := range people {
		if !a.avatarStore.Owns(person.ProfileURL) {
			continue
		}
		adopted, err := a.avatarStore.Adopt(person.ID, person.Name)
		if err != nil {
			if a.logger != nil {
				a.logger.Warnf("adopt actor avatar failed: actor=%s err=%v", person.Name, err)
			}
			continue
		}
		if adopted == "" || samePathValue(adopted, person.ProfileURL) {
			continue
		}
		if err := a.db.Model(&model.Person{}).Where("id = ?", person.ID).Update("profile_url", adopted).Error; err != nil && a.logger != nil {
			a.logger.Warnf("persist adopted actor avatar failed: actor=%s err=%v", person.Name, err)
		}
	}
}

func samePathValue(left, right string) bool {
	return strings.EqualFold(filepath.Clean(strings.TrimSpace(left)), filepath.Clean(strings.TrimSpace(right)))
}

func (a *App) backfillActorStatsAvatars(rows []actorStatsRow) int {
	if a == nil || a.avatarService == nil || a.db == nil {
		return 0
	}

	type avatarResult struct {
		person *model.Person
		err    error
	}
	jobs := make(chan int)
	completed := make(chan avatarResult, len(rows))
	// Six parallel workers were themselves enough of a burst to get the source
	// to start refusing, which cost more avatars than the parallelism won.
	workerCount := 3
	if len(rows) < workerCount {
		workerCount = len(rows)
	}
	deadline := time.Now().Add(actorAvatarBackfillBudget)

	var workers sync.WaitGroup
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				row := rows[index]
				person := &model.Person{ID: row.ID, Name: row.Name, ProfileURL: row.ProfileURL}
				changed, err := a.restoreOrFetchActorAvatar(person)
				if !changed && err == nil {
					continue
				}
				completed <- avatarResult{person: person, err: err}
			}
		}()
	}

	for index := range rows {
		// A throttled source can keep a run going for a very long time. Stop
		// handing out work once the budget is spent; whatever is left stays
		// missing and the next run — or the button — picks it up.
		if time.Now().After(deadline) {
			break
		}
		if strings.TrimSpace(rows[index].ProfileURL) == "" {
			jobs <- index
		}
	}
	close(jobs)
	workers.Wait()
	close(completed)

	filled := 0
	for result := range completed {
		if result.err != nil {
			if a.logger != nil {
				a.logger.Debugf("backfill actor avatar failed: actor=%s err=%v", result.person.Name, result.err)
			}
			continue
		}
		if err := a.db.Model(&model.Person{}).
			Where("id = ?", result.person.ID).
			Updates(map[string]any{
				"profile_url":   result.person.ProfileURL,
				"avatar_source": result.person.AvatarSource,
			}).Error; err != nil {
			if a.logger != nil {
				a.logger.Warnf("persist actor avatar failed: actor=%s err=%v", result.person.Name, err)
			}
			continue
		}
		filled++
	}
	return filled
}

// GetGenreStats 获取类别聚合统计
func (a *App) GetGenreStats(libraryID string) ([]StatsItem, error) {
	var genresStrs []string
	err := a.db.Model(&model.Media{}).Where("library_id = ?", libraryID).Pluck("genres", &genresStrs).Error
	if err != nil {
		return nil, err
	}

	actorKeys := a.buildLibraryActorKeySet(libraryID)
	counts := make(map[string]int)
	for _, s := range genresStrs {
		parts := strings.Split(s, ",")
		for _, g := range parts {
			g = normalizeGenreName(g)
			if isBrowsableGenre(g, actorKeys) {
				counts[g]++
			}
		}
	}

	var results []StatsItem
	for name, count := range counts {
		results = append(results, StatsItem{
			Name:        name,
			Count:       count,
			FilterValue: name,
		})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Count > results[j].Count })
	return results, nil
}

// GetSeriesStats 获取系列聚合统计
func (a *App) GetSeriesStats(libraryID string) ([]StatsItem, error) {
	tagRegex := regexp.MustCompile(`<[^>]*>`)

	type Result struct {
		ID         string
		Title      string
		PosterPath string
		Count      int
	}
	var rawResults []Result
	err := a.db.Raw(`
		SELECT s.id, s.title, s.poster_path, COUNT(m.id) as count
		FROM series s
		JOIN media m ON s.id = m.series_id
		WHERE s.library_id = ?
		GROUP BY s.id
		ORDER BY count DESC
	`, libraryID).Scan(&rawResults).Error
	if err != nil {
		return nil, err
	}

	var results []StatsItem
	for _, r := range rawResults {
		// 清洗 Title 中的 XML/HTML 标签
		cleanTitle := tagRegex.ReplaceAllString(r.Title, "")
		cleanTitle = strings.TrimSpace(cleanTitle)
		if cleanTitle == "" {
			continue
		}

		results = append(results, StatsItem{
			Name:        cleanTitle,
			Count:       r.Count,
			Image:       r.PosterPath,
			FilterValue: r.ID,
		})
	}
	return results, nil
}

func (a *App) GetMediaDetail(mediaID string) (*model.Media, error) {
	var media model.Media
	if err := a.db.Preload("Series").First(&media, "id = ?", mediaID).Error; err != nil {
		return nil, err
	}
	if repaired, err := a.repairMissingMediaFilePath(&media); err != nil {
		a.logger.Warnf("repair missing media file path failed: media=%s path=%s err=%v", media.ID, media.FilePath, err)
	} else if repaired {
		a.logger.Infof("repaired missing media file path: media=%s path=%s", media.ID, media.FilePath)
	}

	if shouldAutoCompleteDetailMetadata(&media) {
		a.scanner.EnqueueMetadataCompletion(media.ID, true)
	}

	artworkChanged := false
	if media.FilePath != "" {
		nfoService := service.NewNFOService(a.logger)
		if service.NeedsLocalMetadataRepair(&media) {
			nfoPath := ""
			if a.scanner != nil {
				nfoPath = a.scanner.FindNFOForMedia(media.FilePath)
			} else {
				nfoPath = nfoService.FindNFOForMedia(media.FilePath)
			}
			if nfoPath != "" {
				if err := nfoService.ParseMovieNFO(nfoPath, &media); err != nil {
					a.logger.Debugf("repair media local NFO failed: %s, err=%v", nfoPath, err)
				} else if err := a.repos.Media.Update(&media); err != nil {
					a.logger.Warnf("persist repaired media metadata failed: %s, err=%v", media.FilePath, err)
				}
			}
		}
		var poster, backdrop string
		if a.scanner != nil {
			poster, backdrop = a.scanner.FindLocalArtworkForMedia(media.FilePath)
		} else {
			poster, backdrop = nfoService.FindLocalImages(filepath.Dir(media.FilePath))
		}
		if poster != "" && (media.PosterPath == "" || strings.Contains(strings.ToLower(filepath.Base(media.PosterPath)), "fanart")) {
			if !sameAppPath(media.PosterPath, poster) {
				media.PosterPath = poster
				artworkChanged = true
			}
		}
		if backdrop != "" && (media.BackdropPath == "" || a.artworkCache == nil || !a.artworkCache.IsCachedPath(media.BackdropPath)) {
			if !sameAppPath(media.BackdropPath, backdrop) {
				media.BackdropPath = backdrop
				artworkChanged = true
			}
		}
	}
	if artworkChanged {
		if err := a.repos.Media.Update(&media); err != nil {
			a.logger.Warnf("persist cached artwork paths failed: media=%s err=%v", media.ID, err)
		}
	}
	actors, actorText := a.resolveMediaActors(&media)
	media.Actors = actors
	media.Actor = actorText
	a.hydrateMediaSearchText(&media)
	service.ApplyDerivedMediaFields(&media)
	a.hydrateMediaState(&media)
	a.cacheMediaArtworkInBackground(media)

	return &media, nil
}

func shouldAutoCompleteDetailMetadata(media *model.Media) bool {
	if media == nil || service.NormalizeMetadataPhase(media.MetadataPhase) != service.MetadataPhaseQuick {
		return false
	}
	return strings.TrimSpace(media.FilePath) != ""
}

func sameAppPath(left string, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}

type MediaDetailBundle struct {
	Detail   *model.Media `json:"detail"`
	Files    []string     `json:"files"`
	Previews []string     `json:"previews"`
	Trailer  string       `json:"trailer"`
}

func (a *App) getMediaFilesByPath(filePath string) []string {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil
	}

	if a.scanner != nil {
		if files := a.scanner.ListMediaFiles(filePath); len(files) > 0 {
			return files
		}
	}

	dir := filepath.Dir(filePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var files []string
	exts := map[string]bool{".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".wmv": true, ".flv": true, ".webm": true, ".ts": true, ".strm": true}

	for _, entry := range entries {
		if !entry.IsDir() {
			if isAdjacentTrailerFile(entry.Name()) {
				continue
			}
			if exts[strings.ToLower(filepath.Ext(entry.Name()))] {
				files = append(files, filepath.Join(dir, entry.Name()))
			}
		}
	}
	sort.Strings(files)
	return files
}

func mediaFileExists(filePath string) bool {
	info, err := os.Stat(strings.TrimSpace(filePath))
	return err == nil && info != nil && !info.IsDir()
}

func selectReplacementMediaFile(media *model.Media, files []string) string {
	if media == nil || len(files) == 0 {
		return ""
	}
	if len(files) == 1 {
		return files[0]
	}

	mediaCode := service.ExtractDerivedMediaMetadata(media).Code
	if mediaCode == "" {
		return ""
	}

	matches := make([]string, 0, 1)
	for _, filePath := range files {
		candidate := &model.Media{FilePath: filePath}
		if strings.EqualFold(service.ExtractDerivedMediaMetadata(candidate).Code, mediaCode) {
			matches = append(matches, filePath)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

func (a *App) repairMissingMediaFilePath(media *model.Media) (bool, error) {
	if a == nil || a.repos == nil || media == nil || strings.TrimSpace(media.FilePath) == "" {
		return false, nil
	}
	if mediaFileExists(media.FilePath) {
		return false, nil
	}

	replacement := selectReplacementMediaFile(media, a.getMediaFilesByPath(media.FilePath))
	if replacement == "" || sameAppPath(replacement, media.FilePath) {
		return false, nil
	}

	existing, err := a.repos.Media.FindByFilePathInLibrary(media.LibraryID, replacement)
	if err == nil && existing != nil && existing.ID != media.ID {
		return false, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, err
	}

	previousPath := media.FilePath
	media.FilePath = replacement
	if err := a.repos.Media.Update(media); err != nil {
		media.FilePath = previousPath
		return false, err
	}
	if a.scanner != nil {
		if err := a.scanner.SyncActorsAfterMediaPathRepair(media, a.db); err != nil {
			a.logger.Warnf("sync actors after media path repair failed: media=%s path=%s err=%v", media.ID, media.FilePath, err)
		}
	}
	return true, nil
}

func (a *App) getMediaPreviewsByPath(filePath string) []string {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil
	}

	if a.scanner != nil {
		// Detail views must reflect the current directory contents even on
		// drives whose directory mtime does not change when files are added.
		a.scanner.InvalidateDirectorySidecars(filepath.Dir(filePath))
		if previews := a.scanner.CollectMediaPreviews(filePath); len(previews) > 0 {
			return previews
		}
	}

	dir := filepath.Dir(filePath)
	requirePrefix := countVideoFilesInDirectory(dir) > 1

	var candidates []previewCandidate
	order := 0
	addCandidate := func(path string, priority int) {
		candidates = append(candidates, previewCandidate{
			path:     path,
			priority: priority,
			groupKey: previewGroupKey(path, dir),
			order:    order,
		})
		order++
	}

	subDirs := []struct {
		name     string
		priority int
	}{
		{name: "extrafanart", priority: 0},
		{name: "behind the scenes", priority: 1},
	}
	for _, sub := range subDirs {
		subPath := filepath.Join(dir, sub.name)
		if entries, err := os.ReadDir(subPath); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				path := filepath.Join(subPath, entry.Name())
				if isPreviewImage(path) && previewBelongsToMediaFile(entry.Name(), filePath, requirePrefix) {
					addCandidate(path, sub.priority)
				}
			}
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].priority != candidates[j].priority {
			return candidates[i].priority < candidates[j].priority
		}
		leftName := strings.ToLower(filepath.Base(candidates[i].path))
		rightName := strings.ToLower(filepath.Base(candidates[j].path))
		if leftName != rightName {
			return service.NaturalLess(leftName, rightName)
		}
		return candidates[i].order < candidates[j].order
	})

	var previews []string
	seenPaths := make(map[string]bool)
	seenGroups := make(map[string]bool)
	for _, candidate := range candidates {
		if seenPaths[candidate.path] {
			continue
		}
		if candidate.groupKey != "" && seenGroups[candidate.groupKey] {
			continue
		}
		seenPaths[candidate.path] = true
		if candidate.groupKey != "" {
			seenGroups[candidate.groupKey] = true
		}
		previews = append(previews, candidate.path)
	}

	return previews
}

func (a *App) getMediaPreviews(media *model.Media) []string {
	if media == nil {
		return nil
	}

	previews := a.getMediaPreviewsByPath(media.FilePath)
	if a.scanner == nil {
		return previews
	}
	// 磁盘上没有剧照目录时，只可能有截帧生成的预览图。
	if len(previews) == 0 {
		return a.scanner.GeneratedMediaPreviews(media.ID)
	}
	// 缓存要跟当前的来源图片对得上，否则 extrafanart 有增减时会一直显示旧的那批。
	if cached := a.scanner.CachedMediaPreviewsForSources(media.ID, previews); len(cached) > 0 {
		return cached
	}
	a.cacheMediaPreviewsInBackground(*media, previews)
	return previews
}

func (a *App) cacheMediaArtworkInBackground(media model.Media) {
	if a == nil || a.scanner == nil || strings.TrimSpace(media.ID) == "" || strings.TrimSpace(media.FilePath) == "" {
		return
	}
	go func() {
		updated := media
		if a.scanner.CacheMediaArtworkForMedia(&updated) {
			if err := a.repos.Media.Update(&updated); err != nil {
				a.logger.Warnf("persist background cached artwork paths failed: media=%s err=%v", updated.ID, err)
			}
		}
	}()
}

func (a *App) cacheMediaPreviewsInBackground(media model.Media, previews []string) {
	if a == nil || a.scanner == nil || strings.TrimSpace(media.ID) == "" || len(previews) == 0 {
		return
	}
	sourcePaths := append([]string(nil), previews...)
	go func() {
		a.scanner.CacheMediaPreviews(&media, sourcePaths, len(sourcePaths))
	}()
}

func (a *App) GetMediaDetailBundle(mediaID string) (*MediaDetailBundle, error) {
	detail, err := a.GetMediaDetail(mediaID)
	if err != nil {
		return nil, err
	}

	return &MediaDetailBundle{
		Detail:   detail,
		Files:    a.getMediaFilesByPath(detail.FilePath),
		Previews: a.getMediaPreviews(detail),
		Trailer:  getMediaTrailerByPath(detail.FilePath),
	}, nil
}

type DesktopSettings struct {
	// 播放设置
	PlayerPath        string `json:"player_path"`
	UseExternalPlayer bool   `json:"use_external_player"`
	LoopPlayback      bool   `json:"loop_playback"`
	ReadFileInfo      bool   `json:"read_file_info"`

	// 外观设置
	Theme             string `json:"theme"`
	PosterRadius      int    `json:"poster_radius"`
	BackdropBlur      int    `json:"backdrop_blur"`
	MinWindowWidth    int    `json:"min_window_width"`
	ShowSubtitleTag   bool   `json:"show_subtitle_tag"`
	ShowResolutionTag bool   `json:"show_resolution_tag"`
	ShowCountTag      bool   `json:"show_count_tag"`
	ShowGenreInList   bool   `json:"show_genre_in_list"`
	ShowSeriesInList  bool   `json:"show_series_in_list"`
	StaticLoading     bool   `json:"static_loading"`

	// 快捷设置
	Hotkey       string `json:"hotkey"`
	MinToTray    bool   `json:"min_to_tray"`
	MaxNoTaskbar bool   `json:"max_no_taskbar"`
	ShowPrompt   bool   `json:"show_prompt"`
	StartWithOS  bool   `json:"start_with_os"`

	// 扫描设置
	SkipNoNfo                   bool   `json:"skip_no_nfo"`
	GetResolution               bool   `json:"get_resolution"`
	UseEverything               bool   `json:"use_everything"`
	EverythingAddr              string `json:"everything_addr"`
	ScanFromVideoDir            bool   `json:"scan_from_video_dir"`
	EnableVideoThumbnail        bool   `json:"enable_video_thumbnail"`
	EnableGfriendsAvatars       bool   `json:"enable_gfriends_avatars"`
	ThumbnailPreviewCount       int    `json:"thumbnail_preview_count"`
	ThumbnailMinDurationSeconds int    `json:"thumbnail_min_duration_seconds"`
	RemoteBindHost              string `json:"remote_bind_host"`
	RemoteUsername              string `json:"remote_username"`
	RemotePassword              string `json:"remote_password"`
	JellyfinEnabled             bool   `json:"jellyfin_enabled"`
	JellyfinPort                int    `json:"jellyfin_port"`
	JellyfinServerName          string `json:"jellyfin_server_name"`

	// Emby 设置
	EmbyEnabled bool   `json:"emby_enabled"`
	EmbyUser    string `json:"emby_user"`
	EmbyURL     string `json:"emby_url"`
	EmbyAPIKey  string `json:"emby_api_key"`
}

var settingsPath = config.DataPath("settings.json")

func (a *App) GetDesktopSettings() (*DesktopSettings, error) {
	var settings DesktopSettings
	var data []byte
	data, err := os.ReadFile(settingsPath)
	if err == nil {
		json.Unmarshal(data, &settings)
	}
	// 设置默认值，确保旧配置文件兼容
	if settings.Theme == "" {
		settings.Theme = "dark"
	}
	if settings.PosterRadius == 0 {
		settings.PosterRadius = 4
	}
	if settings.MinWindowWidth == 0 {
		settings.MinWindowWidth = 1024
	}
	if strings.TrimSpace(settings.EverythingAddr) == "" || strings.EqualFold(strings.TrimSpace(settings.EverythingAddr), "http://127.0.0.1:80") {
		settings.EverythingAddr = "http://127.0.0.1:8077"
	}
	thumbnailDefaults := service.DefaultThumbnailSettings()
	if err != nil || !bytes.Contains(data, []byte(`"enable_video_thumbnail"`)) {
		settings.EnableVideoThumbnail = thumbnailDefaults.Enabled
	}
	if err != nil || !bytes.Contains(data, []byte(`"enable_gfriends_avatars"`)) {
		settings.EnableGfriendsAvatars = true
	}
	if settings.ThumbnailPreviewCount <= 0 {
		settings.ThumbnailPreviewCount = thumbnailDefaults.PreviewCount
	}
	if settings.ThumbnailMinDurationSeconds <= 0 {
		settings.ThumbnailMinDurationSeconds = thumbnailDefaults.MinDurationSeconds
	}
	if strings.TrimSpace(settings.RemoteBindHost) == "" {
		settings.RemoteBindHost = defaultRemoteBindHost
	}
	if settings.JellyfinPort <= 0 {
		settings.JellyfinPort = defaultJellyfinPort
	}
	if strings.TrimSpace(settings.JellyfinServerName) == "" {
		settings.JellyfinServerName = defaultJellyfinServerName
	}
	return &settings, nil
}

func (a *App) UpdateDesktopSettings(settings *DesktopSettings) error {
	if err := a.validateRemoteSettings(settings); err != nil {
		return err
	}

	previous, _ := a.GetDesktopSettings()
	rollback := func(originalErr error) error {
		if previous == nil {
			return originalErr
		}
		if rollbackErr := a.restoreDesktopSettings(previous); rollbackErr != nil {
			return fmt.Errorf("%w; rollback failed: %w", originalErr, rollbackErr)
		}
		return originalErr
	}

	if err := writeDesktopSettingsFile(settingsPath, settings); err != nil {
		return err
	}
	if err := a.syncDesktopIntegration(settings); err != nil {
		return rollback(err)
	}
	if err := a.syncRemoteServices(settings); err != nil {
		return rollback(err)
	}
	return nil
}

func (a *App) restoreDesktopSettings(settings *DesktopSettings) error {
	if settings == nil {
		return nil
	}
	return errors.Join(
		writeDesktopSettingsFile(settingsPath, settings),
		a.syncDesktopIntegration(settings),
		a.syncRemoteServices(settings),
	)
}

func writeDesktopSettingsFile(path string, settings *DesktopSettings) error {
	if settings == nil {
		return fmt.Errorf("settings is nil")
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("settings path is empty")
	}
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replaceFile(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func replaceFile(source string, target string) error {
	if err := os.Rename(source, target); err == nil {
		return nil
	} else if _, statErr := os.Stat(target); statErr != nil {
		return err
	}

	backup := fmt.Sprintf("%s.%d.bak", target, time.Now().UnixNano())
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	if err := os.Rename(source, target); err != nil {
		_ = os.Rename(backup, target)
		return err
	}
	_ = os.Remove(backup)
	return nil
}

// RestartApp 尝试重启软件
func (a *App) RestartApp() {
	a.logger.Infof("Software restart requested...")
	// 极简且保守实现
	// 在开发模式下，通常最好手动重启，避免干扰 wails dev 的热重载
	executable, err := os.Executable()
	if err != nil {
		a.logger.Errorf("Failed to get executable: %v", err)
		return
	}

	if err := startReplacementProcess(executable, os.Args[1:]); err != nil {
		a.logger.Errorf("Failed to restart: %v", err)
		return
	}
	os.Exit(0)
}

func startReplacementProcess(executable string, args []string) error {
	if strings.TrimSpace(executable) == "" {
		return fmt.Errorf("empty executable path")
	}
	cmd := exec.Command(executable, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Start()
}

func startDetachedCommand(cmd *exec.Cmd) error {
	if cmd == nil {
		return fmt.Errorf("launch command is nil")
	}
	configureDetachedCommand(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	return nil
}

func buildOpenFileCommand(filePath string, playerPath string) *exec.Cmd {
	if strings.TrimSpace(playerPath) != "" {
		cmd := exec.Command(playerPath, filePath)
		cmd.Dir = filepath.Dir(filePath)
		return cmd
	}

	switch runtime.GOOS {
	case "windows":
		cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", filepath.Clean(filePath))
		cmd.Dir = filepath.Dir(filePath)
		return cmd
	case "darwin":
		return exec.Command("open", filePath)
	default:
		return exec.Command("xdg-open", filePath)
	}
}

func preferredPlayerPath(settings *DesktopSettings, forceExternal bool) string {
	if settings == nil {
		return ""
	}
	if forceExternal || settings.UseExternalPlayer {
		return strings.TrimSpace(settings.PlayerPath)
	}
	return ""
}

func (a *App) ensureWatched(mediaID string) error {
	if strings.TrimSpace(mediaID) == "" {
		return nil
	}

	var wh model.WatchHistory
	err := a.db.Where("media_id = ? AND user_id = ?", mediaID, desktopUserID).First(&wh).Error
	if err == nil {
		if wh.Completed {
			wh.UpdatedAt = time.Now()
		} else {
			wh.Completed = true
		}
		updateErr := a.repos.WatchHistory.Upsert(&wh)
		if updateErr == nil {
			a.broadcastMediaState(mediaID, boolPtr(true), nil)
		}
		return updateErr
	}
	if err != gorm.ErrRecordNotFound {
		return err
	}

	newWh := model.WatchHistory{
		UserID:    desktopUserID,
		MediaID:   mediaID,
		Completed: true,
	}
	if err := a.repos.WatchHistory.Upsert(&newWh); err != nil {
		return err
	}
	a.broadcastMediaState(mediaID, boolPtr(true), nil)
	return nil
}

func boolPtr(value bool) *bool {
	return &value
}

func (a *App) broadcastMediaState(mediaID string, watched *bool, favorite *bool) {
	if a == nil || a.eventHub == nil || strings.TrimSpace(mediaID) == "" {
		return
	}
	a.eventHub.BroadcastEvent(service.EventMediaStateUpdated, service.MediaStateEventData{
		MediaID:    mediaID,
		IsWatched:  watched,
		IsFavorite: favorite,
		Revision:   a.mediaStateRevision.Add(1),
	})
}

// PlayWithExternalPlayer 调用系统原生的外部播放器或配置播放器打开媒体
func (a *App) PlayWithExternalPlayer(mediaID string) error {
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return err
	}
	settings, _ := a.GetDesktopSettings()
	if err := startDetachedCommand(buildOpenFileCommand(media.FilePath, preferredPlayerPath(settings, true))); err != nil {
		return err
	}
	return nil
}

// OpenMediaFolder 调用本地系统打开文件所属的原生文件管理器
func (a *App) OpenMediaFolder(mediaID string) error {
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return err
	}
	dir := filepath.Dir(media.FilePath)
	cmd := buildOpenFolderCommand(dir)
	return cmd.Start()
}

func buildOpenFolderCommand(dir string) *exec.Cmd {
	dir = filepath.Clean(strings.TrimSpace(dir))
	switch runtime.GOOS {
	case "windows":
		// Use the Windows shell protocol handler instead of Explorer's command
		// line parser. This keeps mapped drives and commas in folder names intact.
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", dir)
	case "darwin":
		return exec.Command("open", dir)
	default:
		return exec.Command("xdg-open", dir)
	}
}

func (a *App) ToggleFavorite(mediaID string) error {
	var fav model.Favorite
	err := a.db.Where("media_id = ? AND user_id = ?", mediaID, desktopUserID).First(&fav).Error
	if err == nil {
		if err := a.db.Delete(&fav).Error; err != nil {
			return err
		}
		a.broadcastMediaState(mediaID, nil, boolPtr(false))
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	newFav := model.Favorite{
		UserID:  desktopUserID,
		MediaID: mediaID,
	}
	if err := a.db.Create(&newFav).Error; err != nil {
		return err
	}
	a.broadcastMediaState(mediaID, nil, boolPtr(true))
	return nil
}

// ToggleWatched 切换已看状态
func (a *App) ToggleWatched(mediaID string) error {
	var wh model.WatchHistory
	err := a.db.Where("media_id = ? AND user_id = ?", mediaID, desktopUserID).First(&wh).Error
	if err == nil {
		wh.Completed = !wh.Completed
		wh.UpdatedAt = time.Now()
		if err := a.repos.WatchHistory.Upsert(&wh); err != nil {
			return err
		}
		a.broadcastMediaState(mediaID, boolPtr(wh.Completed), nil)
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	newWh := model.WatchHistory{
		UserID:    desktopUserID,
		MediaID:   mediaID,
		Completed: true,
	}
	if err := a.repos.WatchHistory.Upsert(&newWh); err != nil {
		return err
	}
	a.broadcastMediaState(mediaID, boolPtr(true), nil)
	return nil
}

// DeleteMedia 只从数据库删除记录，不移动文件
func (a *App) DeleteMedia(mediaID string) error {
	resumeThumbnailGeneration := func() {}
	if a.thumbnailWorker != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		resume, err := a.thumbnailWorker.QuiesceMediaGeneration(ctx, mediaID)
		cancel()
		if err != nil {
			return fmt.Errorf("stop thumbnail generation before deleting media: %w", err)
		}
		resumeThumbnailGeneration = resume
	}
	defer resumeThumbnailGeneration()
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return err
	}
	if _, err := service.RemoveLegacyGeneratedThumbnailFiles(media); err != nil {
		return fmt.Errorf("remove generated thumbnails before deleting media: %w", err)
	}
	if a.artworkCache != nil {
		if err := a.artworkCache.RemoveMedia(mediaID); err != nil {
			if a.logger != nil {
				a.logger.Warnf("remove media artwork cache failed: media=%s err=%v", mediaID, err)
			}
		}
	}
	// 手动移除是「我不要这部片了」，加入时间的存根一并清掉，将来重新加回来
	// 才会被当成新片。扫描自动清理走的不是这条路径，存根会留着——网络盘掉线
	// 造成的误判不该把加入顺序也一起毁了。
	if err := a.repos.Media.ForgetAddedAt(media); err != nil && a.logger != nil {
		a.logger.Warnf("forget library added at failed: media=%s err=%v", mediaID, err)
	}
	return a.repos.Media.DeleteByID(mediaID)
}

func (a *App) CleanOrphanedMediaAssociations() (repository.OrphanedMediaCleanupResult, error) {
	if a.repos == nil || a.repos.Media == nil {
		return repository.OrphanedMediaCleanupResult{}, fmt.Errorf("media repository is not initialized")
	}

	result, err := a.repos.Media.CleanOrphanedMediaAssociations()
	if err != nil {
		if a.logger != nil {
			a.logger.Errorf("clean orphaned media associations failed: %v", err)
		}
		return result, err
	}
	if a.logger != nil && result.Total() > 0 {
		a.logger.Infof("cleaned orphaned media associations: %+v", result)
	}
	return result, nil
}

// OpenNFO 尝试找到并打开关联的 .nfo 文件
func (a *App) OpenNFO(mediaID string) error {
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return err
	}

	// 1. 同名 nfo
	nfoPath := strings.TrimSuffix(media.FilePath, filepath.Ext(media.FilePath)) + ".nfo"
	if _, err := os.Stat(nfoPath); os.IsNotExist(err) {
		// 2. 目录下的 movie.nfo
		dir := filepath.Dir(media.FilePath)
		nfoPath = filepath.Join(dir, "movie.nfo")
	}

	if _, err := os.Stat(nfoPath); os.IsNotExist(err) {
		return fmt.Errorf("找不到对应的 .nfo 文件")
	}

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", filepath.Clean(nfoPath))
	case "darwin":
		cmd = exec.Command("open", nfoPath)
	default:
		cmd = exec.Command("xdg-open", nfoPath)
	}
	return startDetachedCommand(cmd)
}

func (a *App) loadMediaForNFO(mediaID string) (*model.Media, error) {
	var media model.Media
	if err := a.db.Preload("Series").First(&media, "id = ?", mediaID).Error; err != nil {
		return nil, err
	}
	return &media, nil
}

func (a *App) resolveMediaNFOPath(media *model.Media) string {
	nfoService := service.NewNFOService(a.logger)
	if nfoPath := nfoService.FindNFOForMedia(media.FilePath); nfoPath != "" {
		return nfoPath
	}
	return strings.TrimSuffix(media.FilePath, filepath.Ext(media.FilePath)) + ".nfo"
}

func (a *App) GetNFOEditorData(mediaID string) (*service.NFOEditorData, error) {
	media, err := a.loadMediaForNFO(mediaID)
	if err != nil {
		return nil, err
	}

	nfoService := service.NewNFOService(a.logger)
	return nfoService.LoadEditorData(a.resolveMediaNFOPath(media), media)
}

func (a *App) syncMediaFromNFO(mediaID string, nfoPath string) error {
	media, err := a.loadMediaForNFO(mediaID)
	if err != nil {
		return fmt.Errorf("load media after NFO save: %w", err)
	}

	nfoService := service.NewNFOService(a.logger)
	updated := *media
	if err := nfoService.ParseMovieNFO(nfoPath, &updated); err != nil {
		return fmt.Errorf("parse saved NFO: %w", err)
	}

	var poster, backdrop string
	if a.scanner != nil {
		poster, backdrop = a.scanner.FindLocalArtworkForMedia(media.FilePath)
	} else {
		poster, backdrop = nfoService.FindLocalImages(filepath.Dir(media.FilePath))
	}
	if poster != "" || backdrop != "" {
		if poster != "" {
			updated.PosterPath = poster
		}
		if backdrop != "" {
			updated.BackdropPath = backdrop
		}
	}
	if a.scanner != nil {
		a.scanner.CacheMediaArtworkForMedia(&updated)
	}

	service.ApplyDerivedMediaFields(&updated)

	updates := map[string]interface{}{
		"title":                   updated.Title,
		"orig_title":              updated.OrigTitle,
		"year":                    updated.Year,
		"overview":                updated.Overview,
		"rating":                  updated.Rating,
		"runtime":                 updated.Runtime,
		"genres":                  updated.Genres,
		"studio":                  updated.Studio,
		"maker":                   updated.Maker,
		"label":                   updated.Label,
		"code":                    updated.Code,
		"code_prefix":             updated.CodePrefix,
		"metadata_score":          updated.MetadataScore,
		"poster_path":             updated.PosterPath,
		"backdrop_path":           updated.BackdropPath,
		"nfo_extra_fields":        updated.NfoExtraFields,
		"nfo_raw_xml":             updated.NfoRawXml,
		"nfo_mod_time":            updated.NfoModTime,
		"release_date_normalized": updated.ReleaseDateNormalized,
	}
	if err := a.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Media{}).Where("id = ?", mediaID).Updates(updates).Error; err != nil {
			return fmt.Errorf("update media after NFO save: %w", err)
		}
		if a.scanner != nil {
			if err := a.scanner.SyncActorsForMediaStrictWithDB(&updated, tx); err != nil {
				return fmt.Errorf("sync actors after NFO save: %w", err)
			}
		}
		if err := repository.RefreshMediaSearchIndex(tx, mediaID); err != nil {
			return fmt.Errorf("refresh media search index after NFO save: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (a *App) SaveNFOEditorData(mediaID string, data *service.NFOEditorData) error {
	media, err := a.loadMediaForNFO(mediaID)
	if err != nil {
		return err
	}
	if data == nil {
		return fmt.Errorf("empty nfo editor data")
	}

	nfoPath := strings.TrimSpace(data.NFOPath)
	if nfoPath == "" {
		nfoPath = a.resolveMediaNFOPath(media)
	}

	nfoService := service.NewNFOService(a.logger)
	if err := nfoService.SaveEditorData(nfoPath, data); err != nil {
		return err
	}

	if err := a.syncMediaFromNFO(mediaID, nfoPath); err != nil {
		return err
	}
	a.bumpRecommendationVersion()
	a.invalidateRecommendationGenres(mediaID)
	return nil
}

// GetMediaFiles 获取当前目录下的所有视频文件
func (a *App) GetMediaFiles(mediaID string) ([]string, error) {
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return nil, err
	}
	return a.getMediaFilesByPath(media.FilePath), nil
}

type resolvedActor struct {
	actor          model.MediaActor
	sortOrder      int
	sourcePriority int
	order          int
}

func (a *App) resolveMediaActors(media *model.Media) ([]model.MediaActor, string) {
	resolved := make(map[string]*resolvedActor)
	orderCounter := 0

	register := func(name, personID string, sortOrder, sourcePriority int) {
		cleaned := normalizeActorName(name)
		if cleaned == "" {
			return
		}

		key := actorKey(cleaned)
		if key == "" {
			return
		}

		if sortOrder < 0 {
			sortOrder = 9999
		}

		existing, ok := resolved[key]
		if !ok {
			resolved[key] = &resolvedActor{
				actor: model.MediaActor{
					ID:   personID,
					Name: cleaned,
				},
				sortOrder:      sortOrder,
				sourcePriority: sourcePriority,
				order:          orderCounter,
			}
			orderCounter++
			return
		}

		if existing.actor.ID == "" && personID != "" {
			existing.actor.ID = personID
		}
		if sortOrder < existing.sortOrder {
			existing.sortOrder = sortOrder
		}
		if sourcePriority < existing.sourcePriority || (sourcePriority == existing.sourcePriority && isBetterActorName(cleaned, existing.actor.Name)) {
			existing.actor.Name = cleaned
			existing.sourcePriority = sourcePriority
		}
	}

	var mediaPeople []model.MediaPerson
	if rows, err := a.repos.MediaPerson.ListByMediaID(media.ID); err == nil {
		mediaPeople = rows
	}

	nfoService := service.NewNFOService(a.logger)
	nfoPath := ""
	if a.scanner != nil {
		nfoPath = a.scanner.FindNFOForMedia(media.FilePath)
	} else {
		nfoPath = nfoService.FindNFOForMedia(media.FilePath)
	}
	hasNFOActors := false
	if nfoPath != "" {
		if nfoActors, _, err := nfoService.GetActorsFromNFO(nfoPath); err == nil {
			for idx, nfoActor := range nfoActors {
				sortOrder := nfoActor.SortOrder
				if sortOrder == 0 {
					sortOrder = idx
				}
				before := len(resolved)
				register(nfoActor.Name, "", sortOrder, 0)
				if len(resolved) > before {
					hasNFOActors = true
				}
			}
		}
	}
	if !hasNFOActors {
		for idx, mediaPerson := range mediaPeople {
			if !strings.EqualFold(mediaPerson.Role, "actor") {
				continue
			}
			sortOrder := mediaPerson.SortOrder
			if sortOrder == 0 {
				sortOrder = idx
			}
			register(mediaPerson.Person.Name, mediaPerson.PersonID, sortOrder, 1)
		}
	}

	if len(resolved) == 0 {
		return nil, ""
	}

	items := make([]*resolvedActor, 0, len(resolved))
	for _, item := range resolved {
		if item.actor.ID == "" {
			person, err := a.repos.Person.FindByName(item.actor.Name)
			if err == nil && person != nil {
				item.actor.ID = person.ID
			}
		}
		items = append(items, item)
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].sortOrder != items[j].sortOrder {
			return items[i].sortOrder < items[j].sortOrder
		}
		if items[i].sourcePriority != items[j].sourcePriority {
			return items[i].sourcePriority < items[j].sourcePriority
		}
		return items[i].order < items[j].order
	})

	actors := make([]model.MediaActor, 0, len(items))
	names := make([]string, 0, len(items))
	for _, item := range items {
		actors = append(actors, item.actor)
		names = append(names, item.actor.Name)
	}

	return actors, strings.Join(names, ", ")
}

func normalizeActorName(name string) string {
	name = strings.TrimSpace(name)
	name = regexp.MustCompile(`[?？]+$`).ReplaceAllString(name, "")
	name = regexp.MustCompile(`[\(\[]\d+[\)\]]$`).ReplaceAllString(name, "")

	var builder strings.Builder
	lastWasSpace := false
	for _, r := range name {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			builder.WriteRune(r)
			lastWasSpace = false
		case strings.ContainsRune("-.&'·・", r):
			builder.WriteRune(r)
			lastWasSpace = false
		case unicode.IsSpace(r) || r == '_' || r == '/' || r == '\\':
			if builder.Len() > 0 && !lastWasSpace {
				builder.WriteRune(' ')
				lastWasSpace = true
			}
		}
	}

	cleaned := strings.TrimSpace(builder.String())
	cleaned = strings.Trim(cleaned, "-.&'·・ ")
	if isUnknownActorName(cleaned) {
		return ""
	}
	return cleaned
}

func actorKey(name string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

func isUnknownActorName(name string) bool {
	if name == "" {
		return true
	}
	normalized := strings.ToLower(strings.TrimSpace(name))
	switch normalized {
	case "unknown", "unk", "n/a", "na", "none", "演员", "未知", "佚名":
		return true
	}
	return false
}

func actorNameScore(name string) int {
	score := utf8.RuneCountInString(name) * 4
	if strings.Contains(name, " ") {
		score += 2
	}
	if regexp.MustCompile(`[?？_<>\[\]\{\}\|]`).MatchString(name) {
		score -= 12
	}
	if isUnknownActorName(name) {
		score -= 100
	}
	return score
}

func isBetterActorName(candidate, current string) bool {
	return actorNameScore(candidate) > actorNameScore(current)
}

type previewCandidate struct {
	path     string
	priority int
	groupKey string
	order    int
}

var previewImageExts = map[string]bool{".jpg": true, ".png": true, ".jpeg": true, ".webp": true}
var previewVideoExts = map[string]bool{".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".wmv": true, ".flv": true, ".webm": true, ".m4v": true, ".ts": true, ".strm": true}

func isPreviewImage(path string) bool {
	return previewImageExts[strings.ToLower(filepath.Ext(path))]
}

func isAdjacentTrailerFile(name string) bool {
	stem := strings.ToLower(strings.TrimSuffix(filepath.Base(name), filepath.Ext(name)))
	return stem == "trailer" || strings.HasSuffix(stem, "-trailer")
}

func countVideoFilesInDirectory(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if isAdjacentTrailerFile(entry.Name()) {
			continue
		}
		if previewVideoExts[strings.ToLower(filepath.Ext(entry.Name()))] {
			count++
		}
	}
	return count
}

func normalizePreviewOwnershipStem(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.NewReplacer("_", "-", ".", "-", " ", "-").Replace(value)
	parts := strings.FieldsFunc(value, func(r rune) bool {
		return r == '-'
	})
	return strings.Join(parts, "-")
}

func previewBelongsToMediaFile(name string, mediaFilePath string, requirePrefix bool) bool {
	if !requirePrefix {
		return true
	}
	mediaStem := normalizePreviewOwnershipStem(strings.TrimSuffix(filepath.Base(mediaFilePath), filepath.Ext(mediaFilePath)))
	imageStem := normalizePreviewOwnershipStem(strings.TrimSuffix(name, filepath.Ext(name)))
	if mediaStem == "" || imageStem == "" {
		return false
	}
	return strings.HasPrefix(imageStem, mediaStem+"-")
}

var trailerVideoExts = []string{".mp4", ".m4v", ".mov", ".webm", ".mkv"}

func isTrailerVideo(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	for _, candidate := range trailerVideoExts {
		if ext == candidate {
			return true
		}
	}
	return false
}

// getMediaTrailerByPath 找刮削器下载的预告片。新约定是 trailers/trailer.mp4；
// 同级的 <片名>-trailer.mp4 只作为旧版本文件的兼容回退。
func getMediaTrailerByPath(filePath string) string {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return ""
	}

	dir := filepath.Dir(filePath)
	stem := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	trailerDir := filepath.Join(dir, "trailers")
	for _, ext := range trailerVideoExts {
		candidate := filepath.Join(trailerDir, "trailer"+ext)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}

	entries, err := os.ReadDir(trailerDir)
	if err == nil {
		// 带片名的归属明确，优先于目录内共用的那份。
		var owned, shared []string
		for _, entry := range entries {
			if entry.IsDir() || !isTrailerVideo(entry.Name()) {
				continue
			}
			path := filepath.Join(trailerDir, entry.Name())
			if previewBelongsToMediaFile(entry.Name(), filePath, true) {
				owned = append(owned, path)
			} else {
				shared = append(shared, path)
			}
		}
		sort.Strings(owned)
		sort.Strings(shared)
		if len(owned) > 0 {
			return owned[0]
		}
		if len(shared) > 0 {
			return shared[0]
		}
	}

	// 兼容此前已经下载到媒体目录旁边的旧文件；新下载不会再走这里。
	for _, ext := range trailerVideoExts {
		candidate := filepath.Join(dir, stem+"-trailer"+ext)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func previewGroupKey(path, rootDir string) string {
	name := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	name = strings.NewReplacer("_", "-", ".", "-", " ", "-").Replace(name)
	tokens := strings.FieldsFunc(name, func(r rune) bool {
		return r == '-'
	})

	var kept []string
	removedCategory := false
	for _, token := range tokens {
		switch token {
		case "", "poster", "fanart", "thumb", "cover", "folder", "backdrop", "preview", "landscape", "image", "images":
			if token != "" {
				removedCategory = true
			}
			continue
		default:
			kept = append(kept, token)
		}
	}

	if len(kept) == 0 && removedCategory && filepath.Clean(filepath.Dir(path)) == filepath.Clean(rootDir) {
		return "primary"
	}
	if len(kept) == 0 {
		return name
	}
	return strings.Join(kept, "-")
}

// GetMediaPreviews 收集本地预览图片（由高到低优先级：extrafanart > BTS > thumb > fanart > poster）
func (a *App) GetMediaPreviews(mediaID string) ([]string, error) {
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return nil, err
	}
	return a.getMediaPreviews(media), nil
}

type playbackEventSink struct{ app *App }

func (s playbackEventSink) MediaStateUpdated(event player.StateEvent) {
	if s.app == nil || s.app.eventHub == nil {
		return
	}
	completed := event.Completed
	isWatched := event.IsWatched
	position, duration, progress := event.Position, event.Duration, event.ProgressPercent
	lastWatchedAt := event.LastWatchedAt
	playbackState := string(event.PlaybackState)
	s.app.eventHub.BroadcastEvent(service.EventMediaStateUpdated, service.MediaStateEventData{
		MediaID: event.MediaID, Position: &position, Duration: &duration,
		ProgressPercent: &progress, Completed: &completed, IsWatched: &isWatched,
		LastWatchedAt: &lastWatchedAt, PlaybackState: &playbackState, Revision: s.app.mediaStateRevision.Add(1),
	})
}

// resolvePlaybackPath only repairs the library's primary file. A missing
// explicitly selected alternate must never silently play a different version.
func (a *App) resolvePlaybackPath(media *model.Media, requested string) (string, error) {
	path := strings.TrimSpace(requested)
	if path == "" {
		path = strings.TrimSpace(media.FilePath)
	}
	if path == "" {
		return "", errors.New("empty file path")
	}
	if mediaFileExists(path) {
		return path, nil
	}
	if model.NormalizePathKey(path) == model.NormalizePathKey(media.FilePath) {
		repaired, err := a.repairMissingMediaFilePath(media)
		if err != nil {
			return path, fmt.Errorf("repair missing media file path: %w", err)
		}
		if repaired {
			return media.FilePath, nil
		}
	}
	return path, fmt.Errorf("找不到影片文件：%s", path)
}

// PlayMedia starts playback and tracks progress against the stable media ID.
func (a *App) PlayMedia(mediaID string, filePath string) error {
	return a.playMedia(mediaID, filePath, nil)
}

func (a *App) playMedia(mediaID string, filePath string, startPosition *time.Duration) error {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return fmt.Errorf("empty media ID")
	}
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return err
	}
	totalStart := time.Now()
	targetPath, err := a.resolvePlaybackPath(media, filePath)
	if err != nil {
		return err
	}
	if a.builtinPlaybackEnabled() && a.eventHub != nil {
		// 内置播放器由前端打开（它知道当前列表，用来切上一部 / 下一部）；
		// 续播位置在 BuiltinPlayerOpen 里读，RestartMedia 已经先清零了。
		a.eventHub.BroadcastEvent(eventPlayerOpenBuiltin, map[string]string{"media_id": media.ID, "file_path": targetPath})
		appendPlayLatencyLog("OK_BUILTIN path=%q media=%q total=%s", targetPath, media.ID, time.Since(totalStart))
		return nil
	}
	if a.playback != nil {
		settings, _ := a.GetDesktopSettings()
		playerPath := preferredPlayerPath(settings, false)
		if isPotPlayerExecutable(playerPath) {
			var err error
			if startPosition != nil {
				err = a.playback.PlayAt(a.ctx, media.ID, targetPath, playerPath, *startPosition)
			} else {
				err = a.playback.Play(a.ctx, media.ID, targetPath, playerPath)
			}
			if err == nil {
				appendPlayLatencyLog("OK_TRACKING path=%q media=%q total=%s", targetPath, media.ID, time.Since(totalStart))
				return nil
			}
			var startedWarning *player.StartedWithoutSyncError
			if errors.As(err, &startedWarning) {
				a.logger.Warnf("PotPlayer started without progress sync: media=%s err=%v", media.ID, err)
				if a.eventHub != nil {
					a.eventHub.BroadcastEvent(service.EventPlayerSyncWarning, map[string]string{"media_id": media.ID, "message": err.Error()})
				}
				appendPlayLatencyLog("OK_SYNC_DISABLED path=%q media=%q total=%s err=%v", targetPath, media.ID, time.Since(totalStart), err)
				return nil
			}
			if !errors.Is(err, player.ErrUnsupported) {
				return err
			}
		}
	}
	settings, _ := a.GetDesktopSettings()
	playerPath := preferredPlayerPath(settings, false)
	if err := startDetachedCommand(buildOpenFileCommand(targetPath, playerPath)); err != nil {
		appendPlayLatencyLog("FAIL path=%q player=%q total=%s err=%v", targetPath, playerPath, time.Since(totalStart), err)
		return err
	}
	appendPlayLatencyLog("OK_UNTRACKED path=%q media=%q player=%q total=%s", targetPath, media.ID, playerPath, time.Since(totalStart))
	// 没配外部播放器时会走系统默认程序，进度不可能回传。以前这里是完全静默的，
	// 结果就是「播完回来没有进度条」而没有任何线索。故意选了别的播放器的不打扰。
	if playerPath == "" && a.eventHub != nil {
		a.eventHub.BroadcastEvent(service.EventPlayerSyncWarning, map[string]string{
			"media_id": media.ID,
			"message":  "已用系统默认程序播放，未记录进度：请在设置里启用外部播放器并指向 PotPlayer",
		})
	}
	return nil
}

// RestartMedia clears the persisted resume point before launching playback.
// The watched flag is intentionally preserved: restarting is not marking unseen.
func (a *App) RestartMedia(mediaID string, filePath string) error {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return fmt.Errorf("empty media ID")
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if a.playback != nil {
		if err := a.playback.ResetPosition(ctx, mediaID); err != nil {
			return err
		}
	} else {
		store := player.NewGormHistoryStore(a.db, desktopUserID)
		history, err := store.Load(ctx, mediaID)
		if err != nil {
			return err
		}
		history.MediaID = mediaID
		history.Position = 0
		history.UpdatedAt = time.Now()
		if err := store.Save(ctx, &history); err != nil {
			return err
		}
		if a.eventHub != nil {
			position, duration, progress := 0.0, history.Duration.Seconds(), 0.0
			completed, isWatched := history.Completed, history.Completed
			lastWatchedAt := history.UpdatedAt
			playbackState := string(player.StateStarting)
			a.eventHub.BroadcastEvent(service.EventMediaStateUpdated, service.MediaStateEventData{
				MediaID: mediaID, Position: &position, Duration: &duration,
				ProgressPercent: &progress, Completed: &completed, IsWatched: &isWatched,
				LastWatchedAt: &lastWatchedAt, PlaybackState: &playbackState,
				Revision: a.mediaStateRevision.Add(1),
			})
		}
	}
	startPosition := time.Duration(0)
	return a.playMedia(mediaID, filePath, &startPosition)
}

func isPotPlayerExecutable(path string) bool {
	name := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	return name == "potplayermini64.exe" || name == "potplayermini.exe" || name == "potplayer64.exe" || name == "potplayer.exe"
}

func appendPlayLatencyLog(format string, args ...interface{}) {
	file, err := os.OpenFile(config.DataPath("logs", "play_latency.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer file.Close()

	line := fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintf(file, "%s %s\n", time.Now().Format(time.RFC3339Nano), line)
}

func (a *App) PlayRandomLibraryMedia(libraryID string) (string, error) {
	var media model.Media
	err := a.db.
		Where("library_id = ? AND file_path <> ''", libraryID).
		Order("RANDOM()").
		Limit(1).
		First(&media).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return "", fmt.Errorf("当前媒体库没有可播放文件")
		}
		return "", err
	}

	if err := a.PlayMedia(media.ID, media.FilePath); err != nil {
		return "", err
	}

	return filepath.Base(media.FilePath), nil
}

type DeleteLibraryResult struct {
	Deleted bool   `json:"deleted"`
	Warning string `json:"warning,omitempty"`
}

// DeleteLibrary 删除一个媒体库及其关联的所有媒体记录
func (a *App) DeleteLibrary(libraryID string) (*DeleteLibraryResult, error) {
	result, err := a.repos.DeleteLibraryAtomic(libraryID)
	if err != nil {
		return nil, err
	}

	var cacheErrs []error
	if a.artworkCache != nil || a.removeMediaCache != nil {
		for _, mediaID := range result.MediaIDs {
			if err := a.removeLibraryMediaCache(mediaID); err != nil {
				a.logger.Warnf("library deleted but artwork cache cleanup failed: media=%s err=%v", mediaID, err)
				cacheErrs = append(cacheErrs, fmt.Errorf("media %s: %w", mediaID, err))
			}
		}
	}
	if len(cacheErrs) > 0 {
		return &DeleteLibraryResult{
			Deleted: true,
			Warning: fmt.Sprintf("cache cleanup incomplete: %v", errors.Join(cacheErrs...)),
		}, nil
	}
	return &DeleteLibraryResult{Deleted: true}, nil
}

// removeOrphanArtwork deletes cached images of media that are no longer in the
// database. Soft-deleted rows still count as present, and any folder a poster
// or backdrop path points into is kept.
func (a *App) removeOrphanArtwork(ctx context.Context) error {
	var rows []struct {
		ID           string
		PosterPath   string
		BackdropPath string
	}
	if err := a.db.Unscoped().Model(&model.Media{}).Select("id, poster_path, backdrop_path").Scan(&rows).Error; err != nil {
		return err
	}
	ids := make([]string, 0, len(rows))
	keep := make([]string, 0, 2*len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		keep = append(keep, row.PosterPath, row.BackdropPath)
	}
	result, err := a.artworkCache.RemoveOrphanMedia(ctx, ids, keep, 24*time.Hour)
	if result.Files > 0 || result.Folders > 0 {
		a.logger.Infof("removed orphan artwork: folders=%d files=%d bytes=%d", result.Folders, result.Files, result.Bytes)
	}
	return err
}

func (a *App) removeLibraryMediaCache(mediaID string) error {
	if a.removeMediaCache != nil {
		return a.removeMediaCache(mediaID)
	}
	if a.artworkCache == nil {
		return nil
	}
	return a.artworkCache.RemoveMedia(mediaID)
}

// ScanLibraryWithMode 带刷新模式的扫描入口
// mode: "incremental" | "overwrite" | "delete_update"
func (a *App) ScanLibraryWithMode(libraryID string, mode string) (*ScanTaskInfo, error) {
	lib, err := a.repos.Library.FindByID(libraryID)
	if err != nil {
		return nil, err
	}
	mode = normalizeScanMode(mode)
	a.logger.Infof("ScanLibraryWithMode: id=%s mode=%s", libraryID, mode)
	task, err := a.registerScanTask(lib, mode)
	if err != nil {
		a.scanMu.Lock()
		active := a.activeScans[lib.ID]
		if active != nil {
			info := active.info
			a.scanMu.Unlock()
			if a.logger != nil {
				a.logger.Infof("scan request joined active task: library=%s task=%s requested_mode=%s active_mode=%s", lib.ID, info.TaskID, mode, info.Mode)
			}
			return &info, nil
		}
		a.scanMu.Unlock()
		return nil, err
	}

	options := service.ScanOptions{
		Mode:        mode,
		Incremental: mode == "incremental",
		// Delete/update mode now handles deletes and sidecar changes inside the
		// main sync pass instead of running a separate full-library existence sweep.
		CleanDeleted: false,
	}
	a.startScanWithOptions(lib, task, options)
	info := task.info
	return &info, nil
}

func (a *App) CancelScan(taskID string) error {
	if a == nil {
		return nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	a.scanMu.Lock()
	task := a.activeScanIDs[taskID]
	if task == nil {
		for _, previous := range a.lastScanTasks {
			if previous.TaskID == taskID {
				a.scanMu.Unlock()
				return nil
			}
		}
		a.scanMu.Unlock()
		return fmt.Errorf("scan task %s is not running", taskID)
	}
	cancel := task.cancel
	a.scanMu.Unlock()
	cancel()
	return nil
}

func (a *App) CancelLibraryScan(libraryID string) error {
	if a == nil {
		return nil
	}
	a.scanMu.Lock()
	task := a.activeScans[strings.TrimSpace(libraryID)]
	a.scanMu.Unlock()
	if task == nil {
		return nil
	}
	return a.CancelScan(task.info.TaskID)
}

func (a *App) GetLastScanTask(libraryID string) *ScanTaskInfo {
	if a == nil {
		return nil
	}
	libraryID = strings.TrimSpace(libraryID)
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	if task := a.activeScans[libraryID]; task != nil {
		info := task.info
		return &info
	}
	info, ok := a.lastScanTasks[libraryID]
	if !ok {
		return nil
	}
	return &info
}

func (a *App) GetLastScanFailure(libraryID string) *ScanTaskInfo {
	if a == nil {
		return nil
	}
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	info, ok := a.lastScanFailures[strings.TrimSpace(libraryID)]
	if !ok {
		return nil
	}
	return &info
}

func (a *App) RetryFailedScan(libraryID string) (*ScanTaskInfo, error) {
	if a == nil {
		return nil, fmt.Errorf("application is unavailable")
	}
	libraryID = strings.TrimSpace(libraryID)
	a.scanMu.Lock()
	failed, ok := a.lastScanFailures[libraryID]
	a.scanMu.Unlock()
	if !ok || !failed.Retryable || (failed.Status != ScanTaskFailed && failed.Status != ScanTaskIncomplete) {
		return nil, fmt.Errorf("library %s has no retryable failed scan", libraryID)
	}
	return a.ScanLibraryWithMode(libraryID, failed.Mode)
}

func (a *App) GetThumbnailFailure(mediaID string) (*service.ThumbnailTaskEventData, error) {
	if a == nil || a.repos == nil || a.repos.Media == nil {
		return nil, fmt.Errorf("media repository is unavailable")
	}
	mediaID = strings.TrimSpace(mediaID)
	if a.thumbnailWorker != nil {
		if failure := a.thumbnailWorker.LastFailure(mediaID); failure != nil {
			return failure, nil
		}
	}
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(media.ThumbnailStatus))
	if status != service.ThumbnailStatusFailed && status != service.ThumbnailStatusPartial {
		return nil, nil
	}
	return &service.ThumbnailTaskEventData{
		MediaID:   media.ID,
		LibraryID: media.LibraryID,
		Path:      media.FilePath,
		Type:      "thumbnail",
		Status:    status,
		Phase:     "generation",
		Message:   media.ThumbnailError,
		Retryable: true,
	}, nil
}

func (a *App) RetryThumbnailTask(mediaID string) (*service.ThumbnailTaskEventData, error) {
	if a == nil || a.thumbnailWorker == nil || a.repos == nil || a.repos.Media == nil {
		return nil, fmt.Errorf("thumbnail worker is unavailable")
	}
	media, err := a.repos.Media.FindByID(strings.TrimSpace(mediaID))
	if err != nil {
		return nil, err
	}
	return a.thumbnailWorker.Retry(media)
}

// SelectDirectory 调起真正的桌面级弹窗选择媒体库路径
func (a *App) SelectDirectory() (string, error) {
	return wailsRuntime.OpenDirectoryDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title: "请选择库文件夹",
	})
}

func (a *App) SelectProgram() (string, error) {
	defaultDirectory := ""
	if settings, err := a.GetDesktopSettings(); err == nil {
		if currentPath := strings.TrimSpace(settings.PlayerPath); currentPath != "" {
			candidateDir := filepath.Dir(currentPath)
			if info, statErr := os.Stat(candidateDir); statErr == nil && info.IsDir() {
				defaultDirectory = candidateDir
			}
		}
	}

	filters := []wailsRuntime.FileFilter{
		{
			DisplayName: "All Files (*.*)",
			Pattern:     "*.*",
		},
	}
	if runtime.GOOS == "windows" {
		filters = append([]wailsRuntime.FileFilter{
			{
				DisplayName: "Programs (*.exe)",
				Pattern:     "*.exe",
			},
		}, filters...)
	}

	return wailsRuntime.OpenFileDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:            "Select Player Program",
		DefaultDirectory: defaultDirectory,
		Filters:          filters,
	})
}

// BackfillMediaPreviews downloads missing preview images beside the media file.
func (a *App) BackfillMediaPreviews(mediaID string, urls []string, limit int) (int, error) {
	media, err := a.GetMediaDetail(mediaID)
	if err != nil {
		return 0, err
	}
	if media == nil || strings.TrimSpace(media.FilePath) == "" {
		return 0, fmt.Errorf("media file path is empty")
	}
	if limit <= 0 || limit > len(urls) {
		limit = len(urls)
	}
	dir := filepath.Join(filepath.Dir(media.FilePath), "extrafanart")
	client := service.NewHTTPClient(30 * time.Second)
	done := 0
	for i, raw := range urls[:limit] {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		dest := filepath.Join(dir, fmt.Sprintf("%s-preview-%03d.jpg", filepath.Base(strings.TrimSuffix(media.FilePath, filepath.Ext(media.FilePath))), i+1))
		if _, e := os.Stat(dest); e == nil {
			continue
		}
		if err := service.DownloadResource(context.Background(), client, raw, dest, service.ValidateImageBytes); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

// BackfillMediaTrailer downloads one provider trailer into the media folder's trailers subdirectory.
func (a *App) BackfillMediaTrailer(mediaID, trailerURL string) (string, error) {
	return a.backfillMediaTrailerContext(context.Background(), mediaID, trailerURL)
}
func (a *App) backfillMediaTrailerContext(ctx context.Context, mediaID, trailerURL string) (string, error) {
	return a.backfillMediaTrailerContextWithOptions(ctx, mediaID, trailerURL, nil, true)
}

func (a *App) backfillMediaTrailerContextWithOptions(ctx context.Context, mediaID, trailerURL string, headers http.Header, replaceInvalid bool) (string, error) {
	media, err := a.GetMediaDetail(mediaID)
	if err != nil {
		return "", err
	}
	if media == nil || strings.TrimSpace(media.FilePath) == "" {
		return "", fmt.Errorf("media file path is empty")
	}
	dest := mediaTrailerPath(media.FilePath)
	ffmpegPath, ffprobePath := "", ""
	if cfg := a.currentConfig(); cfg != nil {
		ffmpegPath = resolveExecutable(cfg.App.FFmpegPath)
		ffprobePath = resolveExecutable(cfg.App.FFprobePath)
	}
	if err := service.DownloadTrailerWithOptions(ctx, service.NewHTTPClient(30*time.Second), trailerURL, dest, headers, ffmpegPath, ffprobePath, replaceInvalid); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	default:
	}
	return dest, nil
}

func mediaTrailerPath(filePath string) string {
	return filepath.Join(filepath.Dir(filePath), "trailers", "trailer.mp4")
}

// BackfillMediaTrailers processes a batch and returns successful paths.
func (a *App) BackfillMediaTrailers(mediaIDs []string, urls map[string]string) ([]string, error) {
	var done []string
	var failures []string
	for _, id := range mediaIDs {
		u := strings.TrimSpace(urls[id])
		if u == "" {
			failures = append(failures, id+": empty trailer url")
			continue
		}
		p, err := a.BackfillMediaTrailer(id, u)
		if err != nil {
			failures = append(failures, id+": "+err.Error())
			continue
		}
		done = append(done, p)
	}
	if len(failures) > 0 {
		return done, fmt.Errorf("%d trailer(s) failed: %s", len(failures), strings.Join(failures, "; "))
	}
	return done, nil
}

type BackfillOptions struct {
	WantTrailer       bool `json:"want_trailer"`
	WantPreviewImages bool `json:"want_preview_images"`
	OnlyMissing       bool `json:"only_missing"`
	ReplaceInvalid    bool `json:"replace_invalid"`
	MaxImages         int  `json:"max_images"`
	MaxRetries        int  `json:"max_retries"`
}
type MediaResourceBackfillPlan struct {
	MediaID        string                      `json:"media_id"`
	Code           string                      `json:"code"`
	Candidates     []service.ResourceCandidate `json:"candidates"`
	TrailerMissing bool                        `json:"trailer_missing"`
	PreviewMissing bool                        `json:"preview_missing"`
}
type MediaResourceBackfillResult struct {
	TrailerStatus string   `json:"trailer_status"`
	ImageTotal    int      `json:"image_total"`
	ImageSuccess  int      `json:"image_success"`
	ImageSkipped  int      `json:"image_skipped"`
	ImageFailed   int      `json:"image_failed"`
	Stage         string   `json:"stage,omitempty"`
	Current       int      `json:"current"`
	Total         int      `json:"total"`
	Errors        []string `json:"errors,omitempty"`
}
type MediaResourceBackfillTask struct {
	ID      string                       `json:"id"`
	MediaID string                       `json:"media_id"`
	Status  string                       `json:"status"`
	Message string                       `json:"message"`
	Options BackfillOptions              `json:"options"`
	Result  *MediaResourceBackfillResult `json:"result,omitempty"`
	Plan    *MediaResourceBackfillPlan   `json:"plan,omitempty"`
}

func mediaResourceCode(m *model.Media) string {
	if m == nil {
		return ""
	}
	if strings.TrimSpace(m.Code) != "" {
		return strings.TrimSpace(m.Code)
	}
	base := strings.TrimSuffix(filepath.Base(m.FilePath), filepath.Ext(m.FilePath))
	return strings.TrimSpace(base)
}

// PlanMediaResourceBackfill discovers candidates without downloading anything.
func (a *App) PlanMediaResourceBackfill(mediaID string, options BackfillOptions) (*MediaResourceBackfillPlan, error) {
	return a.planMediaResourceBackfill(context.Background(), mediaID, options, true)
}

func (a *App) planMediaResourceBackfill(ctx context.Context, mediaID string, options BackfillOptions, firstOnly bool) (*MediaResourceBackfillPlan, error) {
	m, err := a.GetMediaDetail(mediaID)
	if err != nil {
		return nil, err
	}
	code := mediaResourceCode(m)
	if code == "" {
		return nil, fmt.Errorf("media code is empty")
	}
	query := service.ResourceQuery{Code: code, Title: m.Title, UseBuiltIn: true}
	var cands []service.ResourceCandidate
	if firstOnly {
		cands, err = service.SearchFirstConfiguredProvider(ctx, query)
	} else {
		cands, err = service.SearchConfiguredProviders(ctx, query)
	}
	if err != nil && len(cands) == 0 {
		return nil, err
	}
	trailerMissing := true
	if p := getMediaTrailerByPath(m.FilePath); p != "" {
		trailerMissing = false
	}
	return &MediaResourceBackfillPlan{MediaID: mediaID, Code: code, Candidates: cands, TrailerMissing: trailerMissing, PreviewMissing: len(cands) > 0}, nil
}

func (a *App) StartMediaResourceBackfill(mediaID string, options BackfillOptions) (string, error) {
	// Validate the media synchronously, but defer provider I/O to the task
	// context.  This makes cancellation effective during the plan/query phase.
	if _, err := a.GetMediaDetail(mediaID); err != nil {
		return "", err
	}
	if !options.WantTrailer && !options.WantPreviewImages {
		options.WantTrailer = true
		options.WantPreviewImages = true
	}
	ctx, cancel := context.WithCancel(context.Background())
	id := uuid.NewString()
	task := &MediaResourceBackfillTask{ID: id, MediaID: mediaID, Status: "running", Options: options}
	a.resourceMu.Lock()
	if a.resourceTasks == nil {
		a.resourceTasks = map[string]*MediaResourceBackfillTask{}
	}
	if a.resourceCancels == nil {
		a.resourceCancels = map[string]context.CancelFunc{}
	}
	if a.resourceActive == nil {
		a.resourceActive = map[string]string{}
	}
	if a.resourceLatest == nil {
		a.resourceLatest = map[string]string{}
	}
	if previous := a.resourceActive[mediaID]; previous != "" {
		a.resourceMu.Unlock()
		cancel()
		return "", fmt.Errorf("media resource task already running for %s", mediaID)
	}
	if a.resourceSlots == nil {
		a.resourceSlots = make(chan struct{}, 2)
	}
	a.resourceTasks[id] = task
	a.resourceCancels[id] = cancel
	a.resourceActive[mediaID] = id
	a.resourceLatest[mediaID] = id
	a.resourceMu.Unlock()
	if a.eventHub != nil {
		snapshot := *task
		a.eventHub.BroadcastEvent("media-resource-backfill-progress", &snapshot)
	}
	go a.runMediaResourceBackfill(ctx, task, options)
	return id, nil
}

// StartMediaResourceBackfillBatch starts independent tasks and continues after
// individual provider failures. The caller can inspect each task separately.
func (a *App) StartMediaResourceBackfillBatch(mediaIDs []string, options BackfillOptions) ([]string, error) {
	ids := make([]string, 0, len(mediaIDs))
	var failures []string
	seen := make(map[string]struct{}, len(mediaIDs))
	for _, mediaID := range mediaIDs {
		mediaID = strings.TrimSpace(mediaID)
		if mediaID == "" {
			failures = append(failures, "<empty media id>")
			continue
		}
		if _, ok := seen[mediaID]; ok {
			continue
		}
		seen[mediaID] = struct{}{}
		id, err := a.StartMediaResourceBackfill(mediaID, options)
		if err != nil {
			failures = append(failures, mediaID+": "+err.Error())
			continue
		}
		ids = append(ids, id)
	}
	if len(failures) > 0 {
		return ids, fmt.Errorf("%d media task(s) failed to start: %s", len(failures), strings.Join(failures, "; "))
	}
	return ids, nil
}
func (a *App) CancelMediaResourceBackfill(taskID string) error {
	a.resourceMu.Lock()
	c := a.resourceCancels[taskID]
	a.resourceMu.Unlock()
	if c == nil {
		return fmt.Errorf("resource task not found")
	}
	c()
	return nil
}
func (a *App) GetMediaResourceBackfill(taskID string) (*MediaResourceBackfillTask, error) {
	a.resourceMu.Lock()
	defer a.resourceMu.Unlock()
	t := a.resourceTasks[taskID]
	if t == nil {
		return nil, fmt.Errorf("resource task not found")
	}
	cp := *t
	if t.Result != nil {
		result := *t.Result
		result.Errors = append([]string(nil), t.Result.Errors...)
		cp.Result = &result
	}
	if t.Plan != nil {
		plan := *t.Plan
		plan.Candidates = append([]service.ResourceCandidate(nil), t.Plan.Candidates...)
		cp.Plan = &plan
	}
	return &cp, nil
}

// GetLatestMediaResourceBackfill lets a remounted detail view reconnect to the
// task that continues running after the user navigates back to the library.
func (a *App) GetLatestMediaResourceBackfill(mediaID string) (*MediaResourceBackfillTask, error) {
	a.resourceMu.Lock()
	defer a.resourceMu.Unlock()
	taskID := a.resourceLatest[mediaID]
	t := a.resourceTasks[taskID]
	if t == nil {
		return nil, nil
	}
	cp := *t
	if t.Result != nil {
		result := *t.Result
		result.Errors = append([]string(nil), t.Result.Errors...)
		cp.Result = &result
	}
	if t.Plan != nil {
		plan := *t.Plan
		plan.Candidates = append([]service.ResourceCandidate(nil), t.Plan.Candidates...)
		cp.Plan = &plan
	}
	return &cp, nil
}

func (a *App) tryMediaResourceTrailer(ctx context.Context, mediaID string, cand service.ResourceCandidate, raw string, retries int, replaceInvalid bool) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("empty trailer url")
	}
	headers := resourceProviderHeaders(cand)
	var trailerErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			// Signed JavDB App manifests are short-lived; refresh the provider
			// response instead of retrying an expired URL.
			headers = resourceProviderHeaders(cand)
			if refreshed := fetchResourceCandidate(ctx, cand); refreshed.TrailerURL != "" {
				raw = refreshed.TrailerURL
			}
		}
		_, trailerErr = a.backfillMediaTrailerContextWithOptions(ctx, mediaID, raw, headers, replaceInvalid)
		if trailerErr == nil || ctx.Err() != nil || attempt == retries {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	return trailerErr
}

var trailerResourceProviderOrder = []string{"thejavdb_api", "javdb_app", "javdb"}
var previewResourceProviderOrder = []string{"javdb_api", "javdb", "thejavdb_api", "javbus", "avmoo", "freejavbt", "iqqtv", "libredmm"}

func mergeResourceCandidates(groups ...[]service.ResourceCandidate) []service.ResourceCandidate {
	var merged []service.ResourceCandidate
	seen := make(map[string]struct{})
	for _, group := range groups {
		for _, candidate := range group {
			key := candidate.Provider + "\x00" + candidate.DetailURL
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, candidate)
		}
	}
	return merged
}

func orderedResourceCandidates(candidates []service.ResourceCandidate, providers []string) []service.ResourceCandidate {
	ordered := make([]service.ResourceCandidate, 0, len(candidates))
	for _, provider := range providers {
		for _, candidate := range candidates {
			if candidate.Provider == provider {
				ordered = append(ordered, candidate)
			}
		}
	}
	return ordered
}

func previewSourceAccepted(result *MediaResourceBackfillResult) bool {
	return result != nil && (result.ImageSuccess > 0 || result.ImageSkipped > 0)
}

func limitPreviewSourceURLs(urls []string, max int) []string {
	if max <= 0 {
		max = 20
	}
	if len(urls) <= max {
		return urls
	}
	return urls[:max]
}

func (a *App) runMediaResourceBackfill(ctx context.Context, task *MediaResourceBackfillTask, options BackfillOptions) {
	if a.resourceSlots != nil {
		select {
		case a.resourceSlots <- struct{}{}:
		case <-ctx.Done():
			a.finishMediaResourceTask(task, &MediaResourceBackfillResult{TrailerStatus: "canceled"}, "canceled", ctx.Err().Error())
			return
		}
		defer func() { <-a.resourceSlots }()
	}
	r := &MediaResourceBackfillResult{TrailerStatus: "skipped", Stage: "starting"}
	a.resourceMu.Lock()
	task.Result = r
	a.resourceMu.Unlock()
	defer func() {
		a.resourceMu.Lock()
		if a.resourceCancels != nil {
			delete(a.resourceCancels, task.ID)
		}
		if a.resourceActive != nil && a.resourceActive[task.MediaID] == task.ID {
			delete(a.resourceActive, task.MediaID)
		}
		finished := *task
		if task.Result != nil {
			result := *task.Result
			result.Errors = append([]string(nil), task.Result.Errors...)
			finished.Result = &result
		}
		a.resourceMu.Unlock()
		if a.eventHub != nil {
			a.eventHub.BroadcastEvent("media-resource-backfill-finished", &finished)
		}
	}()
	m, err := a.GetMediaDetail(task.MediaID)
	if err != nil {
		r.Errors = []string{err.Error()}
		a.setMediaResourceTaskState(task, "failed", err.Error())
		return
	}
	if err := ctx.Err(); err != nil {
		a.setMediaResourceTaskState(task, "canceled", err.Error())
		return
	}
	if task.Plan == nil {
		plan, planErr := a.planMediaResourceBackfill(ctx, task.MediaID, options, true)
		if planErr != nil {
			if ctx.Err() != nil {
				a.setMediaResourceTaskState(task, "canceled", ctx.Err().Error())
			} else {
				r.Errors = append(r.Errors, planErr.Error())
				a.setMediaResourceTaskState(task, "failed", planErr.Error())
			}
			return
		}
		a.resourceMu.Lock()
		task.Plan = plan
		a.resourceMu.Unlock()
	}
	max := options.MaxImages
	if max <= 0 {
		max = 20
	}
	previews := a.getMediaPreviews(m)
	r.ImageTotal = 0
	fanartOrdinal := 1
	retries := options.MaxRetries
	if retries <= 0 {
		retries = 1
	}
	if retries > 3 {
		retries = 3
	}
	r.Stage = "provider"
	a.publishMediaResourceResult(task, r)
	fullCandidates, searchErr := service.SearchConfiguredProviders(ctx, service.ResourceQuery{Code: mediaResourceCode(m), Title: m.Title, UseBuiltIn: true})
	if searchErr != nil {
		r.Errors = append(r.Errors, searchErr.Error())
	}
	if err := ctx.Err(); err != nil {
		a.setMediaResourceTaskState(task, "canceled", err.Error())
		return
	}
	candidates := mergeResourceCandidates(fullCandidates, task.Plan.Candidates)
	r.Total = len(candidates)
	a.resourceMu.Lock()
	if task.Plan != nil {
		task.Plan.Candidates = append([]service.ResourceCandidate(nil), candidates...)
	}
	a.resourceMu.Unlock()

	type cachedResource struct {
		resource service.MediaResource
	}
	resourceCache := make(map[string]cachedResource, len(candidates))
	fetchCandidate := func(cand service.ResourceCandidate) service.MediaResource {
		key := cand.Provider + "\x00" + cand.DetailURL
		if cached, ok := resourceCache[key]; ok {
			return cached.resource
		}
		r.Current++
		r.Stage = "provider"
		a.publishMediaResourceResult(task, r)
		var resource service.MediaResource
		for attempt := 0; attempt <= retries; attempt++ {
			resource = fetchResourceCandidate(ctx, cand)
			if resource.Error == "" || ctx.Err() != nil || attempt == retries {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
		}
		if resource.Error != "" && ctx.Err() == nil {
			r.Errors = append(r.Errors, cand.Provider+": "+resource.Error)
		}
		resourceCache[key] = cachedResource{resource: resource}
		return resource
	}

	type pendingTrailer struct {
		candidate service.ResourceCandidate
		url       string
	}
	var pendingHLS []pendingTrailer
	if options.WantTrailer {
		for _, cand := range orderedResourceCandidates(candidates, trailerResourceProviderOrder) {
			res := fetchCandidate(cand)
			if err := ctx.Err(); err != nil {
				a.setMediaResourceTaskState(task, "canceled", err.Error())
				return
			}
			if res.TrailerURL == "" {
				continue
			}
			if service.IsHLSURL(res.TrailerURL) {
				// Keep HLS as a fallback. Continue probing later providers so a
				// directly downloadable MP4 wins even when it appears later.
				pendingHLS = append(pendingHLS, pendingTrailer{candidate: cand, url: res.TrailerURL})
			} else {
				r.Stage = "trailer"
				a.publishMediaResourceResult(task, r)
				trailerErr := a.tryMediaResourceTrailer(ctx, task.MediaID, cand, res.TrailerURL, retries, options.ReplaceInvalid)
				if trailerErr == nil {
					r.TrailerStatus = "success"
					break
				} else if errors.Is(trailerErr, context.Canceled) || errors.Is(trailerErr, context.DeadlineExceeded) {
					a.setMediaResourceTaskState(task, "canceled", trailerErr.Error())
					return
				} else {
					r.Errors = append(r.Errors, cand.Provider+" trailer: "+trailerErr.Error())
				}
			}
		}
	}
	if options.WantTrailer && r.TrailerStatus != "success" {
		for _, pending := range pendingHLS {
			r.Stage = "trailer"
			a.publishMediaResourceResult(task, r)
			trailerErr := a.tryMediaResourceTrailer(ctx, task.MediaID, pending.candidate, pending.url, retries, options.ReplaceInvalid)
			if trailerErr == nil {
				r.TrailerStatus = "success"
				break
			}
			if errors.Is(trailerErr, context.Canceled) || errors.Is(trailerErr, context.DeadlineExceeded) {
				a.setMediaResourceTaskState(task, "canceled", trailerErr.Error())
				return
			}
			r.Errors = append(r.Errors, pending.candidate.Provider+" trailer: "+trailerErr.Error())
		}
	}

	if options.WantPreviewImages {
		for _, cand := range orderedResourceCandidates(candidates, previewResourceProviderOrder) {
			res := fetchCandidate(cand)
			if err := ctx.Err(); err != nil {
				a.setMediaResourceTaskState(task, "canceled", err.Error())
				return
			}
			if len(res.PreviewURLs) == 0 {
				continue
			}
			previewURLs := limitPreviewSourceURLs(res.PreviewURLs, max)
			r.ImageTotal = len(previewURLs)
			r.ImageSuccess = 0
			r.ImageSkipped = 0
			r.ImageFailed = 0
			r.Stage = "preview_images"
			a.publishMediaResourceResult(task, r)
			headers := resourceProviderHeaders(cand)
			for _, u := range previewURLs {
				if err := ctx.Err(); err != nil {
					a.setMediaResourceTaskState(task, "canceled", err.Error())
					return
				}
				ext := resourceImageExtension(u)
				dest := numberedFanartPath(filepath.Join(filepath.Dir(m.FilePath), "extrafanart"), fanartOrdinal, ext)
				if info, e := os.Stat(dest); e == nil {
					existingValid := false
					if !info.IsDir() && info.Size() > 0 {
						if imageBytes, readErr := os.ReadFile(dest); readErr == nil && service.ValidateImageBytes(imageBytes) == nil {
							existingValid = true
						}
					}
					if options.OnlyMissing && existingValid {
						r.ImageSkipped++
						if !containsResourcePath(previews, dest) {
							previews = append(previews, dest)
						}
						fanartOrdinal++
						a.publishMediaResourceResult(task, r)
						continue
					}
					if options.ReplaceInvalid || !options.OnlyMissing {
						_ = os.Remove(dest)
					} else {
						r.ImageFailed++
						r.Errors = append(r.Errors, cand.Provider+" image: existing file is invalid")
						fanartOrdinal++
						continue
					}
				}
				var imageErr error
				for attempt := 0; attempt <= retries; attempt++ {
					download := service.DownloadResourceWithHeaders
					if !options.OnlyMissing {
						download = service.DownloadResourceWithHeadersReplacing
					}
					imageErr = download(ctx, service.NewHTTPClient(30*time.Second), u, dest, service.ValidateImageBytes, headers)
					if imageErr == nil || ctx.Err() != nil || attempt == retries {
						break
					}
					select {
					case <-ctx.Done():
					case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
					}
				}
				if imageErr != nil {
					if errors.Is(imageErr, context.Canceled) || errors.Is(imageErr, context.DeadlineExceeded) {
						a.setMediaResourceTaskState(task, "canceled", imageErr.Error())
						return
					}
					r.ImageFailed++
					r.Errors = append(r.Errors, cand.Provider+" image: "+imageErr.Error())
					a.publishMediaResourceResult(task, r)
					continue
				}
				if imageBytes, readErr := os.ReadFile(dest); readErr == nil {
					if actualExt, detectErr := service.DetectImageExtension(imageBytes); detectErr == nil && actualExt != ext {
						actualDest := strings.TrimSuffix(dest, ext) + actualExt
						if renameErr := replaceFile(dest, actualDest); renameErr == nil {
							dest = actualDest
						}
					}
				}
				duplicate := false
				if sum, readErr := fileSHA256(dest); readErr == nil {
					for _, prior := range previews {
						if filepath.Clean(prior) == filepath.Clean(dest) {
							continue
						}
						if priorSum, e2 := fileSHA256(prior); e2 == nil && priorSum == sum {
							duplicate = true
							break
						}
					}
				}
				if duplicate {
					_ = os.Remove(dest)
					r.ImageSkipped++
				} else {
					r.ImageSuccess++
					if !containsResourcePath(previews, dest) {
						previews = append(previews, dest)
					}
					fanartOrdinal++
				}
				a.publishMediaResourceResult(task, r)
			}
			if previewSourceAccepted(r) {
				break
			}
		}
	}
	a.publishMediaResourceResult(task, r)
	if err := ctx.Err(); err != nil {
		a.setMediaResourceTaskState(task, "canceled", err.Error())
	} else {
		var missing []string
		if options.WantTrailer && r.TrailerStatus != "success" {
			missing = append(missing, "trailer was not downloaded")
		}
		if options.WantPreviewImages && r.ImageSuccess == 0 && r.ImageSkipped == 0 {
			missing = append(missing, "preview images were not downloaded")
		}
		if len(missing) > 0 {
			a.setMediaResourceTaskState(task, "failed", strings.Join(missing, "; "))
		} else {
			a.setMediaResourceTaskState(task, "completed", "resource backfill completed")
		}
	}
}

func (a *App) publishMediaResourceResult(task *MediaResourceBackfillTask, result *MediaResourceBackfillResult) {
	a.resourceMu.Lock()
	copyResult := *result
	copyResult.Errors = append([]string(nil), result.Errors...)
	task.Result = &copyResult
	snapshot := *task
	snapshot.Result = &copyResult
	if task.Plan != nil {
		plan := *task.Plan
		plan.Candidates = append([]service.ResourceCandidate(nil), task.Plan.Candidates...)
		snapshot.Plan = &plan
	}
	a.resourceMu.Unlock()
	if a.eventHub != nil {
		a.eventHub.BroadcastEvent("media-resource-backfill-progress", &snapshot)
	}
}

func (a *App) setMediaResourceTaskState(task *MediaResourceBackfillTask, status, message string) {
	a.resourceMu.Lock()
	task.Status = status
	task.Message = message
	a.resourceMu.Unlock()
}

func (a *App) finishMediaResourceTask(task *MediaResourceBackfillTask, result *MediaResourceBackfillResult, status, message string) {
	a.resourceMu.Lock()
	task.Result = result
	task.Status = status
	task.Message = message
	if a.resourceCancels != nil {
		delete(a.resourceCancels, task.ID)
	}
	if a.resourceActive != nil && a.resourceActive[task.MediaID] == task.ID {
		delete(a.resourceActive, task.MediaID)
	}
	snapshot := *task
	if result != nil {
		copyResult := *result
		copyResult.Errors = append([]string(nil), result.Errors...)
		snapshot.Result = &copyResult
	}
	a.resourceMu.Unlock()
	if a.eventHub != nil {
		a.eventHub.BroadcastEvent("media-resource-backfill-finished", &snapshot)
	}
}

func resourceImageExtension(raw string) string {
	lower := strings.ToLower(strings.Split(raw, "?")[0])
	for _, ext := range []string{".png", ".webp", ".jpeg", ".jpg"} {
		if strings.HasSuffix(lower, ext) {
			return ext
		}
	}
	return ".jpg"
}

func numberedFanartPath(dir string, ordinal int, preferredExt string) string {
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif"} {
		candidate := filepath.Join(dir, fmt.Sprintf("fanart%d%s", ordinal, ext))
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return filepath.Join(dir, fmt.Sprintf("fanart%d%s", ordinal, preferredExt))
}

func containsResourcePath(paths []string, target string) bool {
	for _, path := range paths {
		if filepath.Clean(path) == filepath.Clean(target) {
			return true
		}
	}
	return false
}

func resourceProviderHeaders(c service.ResourceCandidate) http.Header {
	headers := make(http.Header)
	cookie := ""
	for _, item := range []struct{ provider, env string }{{"thejavdb_api", "NAVI_THEJAVDB_COOKIE"}, {"javdb_app", "NAVI_JAVDB_COOKIE"}, {"javdb_api", "NAVI_JAVDB_COOKIE"}, {"javdb", "NAVI_JAVDB_COOKIE"}, {"javbus", "NAVI_JAVBUS_COOKIE"}, {"avmoo", "NAVI_AVMOO_COOKIE"}, {"freejavbt", "NAVI_FREEJAVBT_COOKIE"}, {"iqqtv", "NAVI_IQQTV_COOKIE"}, {"libredmm", "NAVI_LIBREDMM_COOKIE"}} {
		if c.Provider == item.provider {
			cookie = os.Getenv(item.env)
			break
		}
	}
	if cookie != "" {
		headers.Set("Cookie", cookie)
	}
	referer := c.DetailURL
	if referer != "" {
		headers.Set("Referer", referer)
	}
	if c.Provider == "javdb_app" {
		for key, values := range service.JavDBAppHeaders() {
			for _, value := range values {
				headers.Set(key, value)
			}
		}
	}
	return headers
}

func fileSHA256(path string) ([32]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(b), nil
}

func fetchResourceCandidate(ctx context.Context, c service.ResourceCandidate) service.MediaResource {
	method := http.MethodGet
	var requestBody io.Reader
	if c.Provider == "avmoo" {
		if parsed, parseErr := url.Parse(c.DetailURL); parseErr == nil {
			movieID := parsed.Query().Get("movieId")
			if movieID != "" {
				method = http.MethodPost
				requestBody = strings.NewReader("movieId=" + url.QueryEscape(movieID))
			}
		}
	}
	req, e := http.NewRequestWithContext(ctx, method, c.DetailURL, requestBody)
	if e != nil {
		return service.MediaResource{Error: e.Error()}
	}
	for key, values := range resourceProviderHeaders(c) {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if c.Provider == "avmoo" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
	}
	resp, e := service.NewHTTPClient(30 * time.Second).Do(req)
	if e != nil {
		return service.MediaResource{Error: e.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return service.MediaResource{Error: fmt.Sprintf("login_required: http %s", resp.Status)}
		}
		return service.MediaResource{Error: fmt.Sprintf("http %s", resp.Status)}
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if e != nil {
		return service.MediaResource{Error: e.Error()}
	}
	contentType := strings.ToLower(resp.Header.Get("content-type"))
	trimmed := strings.TrimSpace(string(b))
	if strings.Contains(contentType, "mpegurl") || strings.HasPrefix(trimmed, "#EXTM3U") {
		return service.MediaResource{TrailerURL: c.DetailURL}
	}
	if looksLikeLoginPage(trimmed) {
		return service.MediaResource{Error: "login_required: provider returned a login page"}
	}
	isJSON := strings.Contains(contentType, "json") || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
	if isJSON {
		if c.Provider == "javdb_app" {
			if r, parseErr := service.ParseJavDBAppResource(b); parseErr == nil {
				return r
			}
		}
		if c.Provider == "avmoo" {
			if r, parseErr := service.ParseAioMovieJSON(b); parseErr == nil {
				return r
			}
		}
		if h, parseErr := service.ParseJavDBAppHLS(b); parseErr == nil {
			return service.MediaResource{TrailerURL: h}
		}
		if r, parseErr := service.ParseTheJavDBJSON(b); parseErr == nil {
			return r
		} else {
			return service.MediaResource{Error: parseErr.Error()}
		}
	}
	r, parseErr := service.ParseProviderHTML(c.Provider, bytes.NewReader(b), c.DetailURL)
	if parseErr != nil {
		return service.MediaResource{Error: parseErr.Error()}
	}
	return r
}

func looksLikeLoginPage(body string) bool {
	body = strings.ToLower(body)
	return (strings.Contains(body, "<form") || strings.Contains(body, "login")) &&
		(strings.Contains(body, "password") || strings.Contains(body, "sign in") || strings.Contains(body, "登录"))
}
