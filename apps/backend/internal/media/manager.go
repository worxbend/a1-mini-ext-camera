package media

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
)

const (
	defaultBackupKeepDays  = 14
	rollbackDeleteTimeout  = 10 * time.Second
	reconcileOrphanEvery   = 5 * time.Minute
)

// Manager coordinates snapshots, MediaMTX staged clip uploads, hybrid/manual timelapses,
// Oracle Object Storage FIFO quota enforcement, and optional daily SQLite backups.
type Manager struct {
	store            *store.Store
	mediaStore       storage.MediaStore
	hub              *hub.Hub
	tokens           *auth.TokenManager
	alerts           *alerts.Engine
	transcoder       Transcoder
	stagingDir       string
	keyPrefix        string
	quotaBytes       int64
	rtspBaseURL      string
	internalMTXToken string
	quiesceAge       time.Duration
	backupKeepDays   int
	intervalTickUnit time.Duration
	logger           *slog.Logger

	workCtx    context.Context
	workCancel context.CancelFunc

	mu               sync.Mutex
	activeJobs       map[string]*timelapseJob   // cameraID -> active timelapse job
	pendingByToken   map[string]*pendingSnap    // uploadToken -> pending snapshot
	pendingByReqID   map[string]*pendingSnap    // requestID -> pending snapshot
	pendingTLByToken map[string]*pendingTLFrame // uploadToken -> pending idle timelapse capture
	pendingTLByReqID map[string]*pendingTLFrame // requestID -> pending idle timelapse capture
	uploadingFiles   map[string]bool
	shuttingDown     bool

	quotaMu sync.Mutex
	wg      sync.WaitGroup
}

// Options configures Manager.
type Options struct {
	Store            *store.Store
	MediaStore       storage.MediaStore
	Hub              *hub.Hub
	Tokens           *auth.TokenManager
	Alerts           *alerts.Engine
	Transcoder       Transcoder
	StagingDir       string
	KeyPrefix        string
	QuotaGB          int
	RTSPBaseURL      string
	InternalMTXToken string
	QuiesceAge       time.Duration
	BackupKeepDays   int
	Logger           *slog.Logger
}

// NewManager creates a media workflow Manager.
func NewManager(opts Options) *Manager {
	if opts.Transcoder == nil {
		opts.Transcoder = NewFFmpeg("ffmpeg", opts.InternalMTXToken)
	}
	if opts.QuiesceAge <= 0 {
		opts.QuiesceAge = 10 * time.Second
	}
	if opts.BackupKeepDays <= 0 {
		opts.BackupKeepDays = defaultBackupKeepDays
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	quota := int64(opts.QuotaGB) * (1 << 30)
	if quota <= 0 {
		quota = 18 * (1 << 30)
	}
	workCtx, workCancel := context.WithCancel(context.Background())
	return &Manager{
		store:            opts.Store,
		mediaStore:       opts.MediaStore,
		hub:              opts.Hub,
		tokens:           opts.Tokens,
		alerts:           opts.Alerts,
		transcoder:       opts.Transcoder,
		stagingDir:       opts.StagingDir,
		keyPrefix:        opts.KeyPrefix,
		quotaBytes:       quota,
		rtspBaseURL:      strings.TrimRight(opts.RTSPBaseURL, "/"),
		internalMTXToken: opts.InternalMTXToken,
		quiesceAge:       opts.QuiesceAge,
		backupKeepDays:   opts.BackupKeepDays,
		intervalTickUnit: time.Second,
		logger:           opts.Logger,
		workCtx:          workCtx,
		workCancel:       workCancel,
		activeJobs:       make(map[string]*timelapseJob),
		pendingByToken:   make(map[string]*pendingSnap),
		pendingByReqID:   make(map[string]*pendingSnap),
		pendingTLByToken: make(map[string]*pendingTLFrame),
		pendingTLByReqID: make(map[string]*pendingTLFrame),
		uploadingFiles:   make(map[string]bool),
	}
}

// QuotaBytes returns the configured maximum tracked bytes in MediaStore.
func (m *Manager) QuotaBytes() int64 { return m.quotaBytes }

// WorkContext returns the drain-aware context for in-flight background work.
// It stays live during Shutdown drain and is only canceled when Shutdown completes or times out.
func (m *Manager) WorkContext() context.Context { return m.workCtx }

// bindWorkContext derives a context from ctx that is also canceled when m.workCtx is canceled
// (e.g. when Shutdown drain expires), ensuring HTTP-initiated ffmpeg/storage/backup work aborts promptly.
func (m *Manager) bindWorkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	workCtx, cancel := context.WithCancel(ctx)
	if m.workCtx.Err() != nil {
		cancel()
		return workCtx, cancel
	}
	stop := context.AfterFunc(m.workCtx, cancel)
	return workCtx, func() {
		stop()
		cancel()
	}
}

// Shutdown cancels interval timelapse tickers and drains all in-flight background uploads,
// ffmpeg assemblies, backups, and quota enforcement until completion or ctx expiry.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.shuttingDown = true
	for _, job := range m.activeJobs {
		if job.cancel != nil {
			job.cancel()
		}
	}
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		m.workCancel()
		return nil
	case <-ctx.Done():
		m.workCancel()
		<-done
		return ctx.Err()
	}
}

func (m *Manager) beginWork() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shuttingDown {
		return false
	}
	m.wg.Add(1)
	return true
}

func (m *Manager) tmpDir() (string, error) {
	dir := filepath.Join(m.stagingDir, "tmp")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	return dir, nil
}

func (m *Manager) internalRTSPURL(streamPath string) string {
	u, err := url.Parse(m.rtspBaseURL)
	if err != nil {
		return m.rtspBaseURL + "/" + streamPath
	}
	if m.internalMTXToken != "" {
		u.User = url.UserPassword("internal", m.internalMTXToken)
	}
	u.Path = "/" + strings.TrimLeft(streamPath, "/")
	return u.String()
}

func (m *Manager) claimUpload(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploadingFiles[path] {
		return false
	}
	m.uploadingFiles[path] = true
	return true
}

func (m *Manager) releaseUpload(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.uploadingFiles, path)
}

func (m *Manager) rollbackDeleteObject(ctx context.Context, key string) {
	if key == "" {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackDeleteTimeout)
	defer cancel()
	if err := m.mediaStore.Delete(delCtx, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
		m.logger.Error("rollback delete of untracked media object failed", "key", key, "error", err)
	}
}
