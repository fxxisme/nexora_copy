package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Server struct {
	root                       string
	dataDir                    string
	imagesDir                  string
	webDist                    string
	cfg                        Config
	store                      *Store
	mux                        *http.ServeMux
	accMu                      sync.Mutex
	authMu                     sync.Mutex
	accountMFALocks            accountOperationLocks
	accountRecoveryLocks       accountOperationLocks
	taskMu                     sync.Mutex
	galleryMu                  sync.Mutex
	settingsMu                 sync.RWMutex
	logMu                      sync.Mutex
	imageSyncWake              chan struct{}
	imageSyncLocks             accountOperationLocks
	storageSettings            atomic.Pointer[imageStorageSettings]
	proxyCursor                uint64
	mihomoMu                   sync.Mutex
	imageEgressMu              sync.Mutex
	imageEgressInflight        map[string]int
	imageEgressQueue           imageFIFO
	imageSettingsMu            sync.RWMutex
	imageBootstrap             imageBootstrapCache
	callStarts                 map[string]callStart
	taskCancels                map[imageTaskKey]context.CancelFunc
	taskRunnerOnce             sync.Once
	imageTasks                 *imageTaskRunner
	stopBackground             context.CancelFunc
	backgroundDone             chan struct{}
	accountPool                *accountPool
	accountRefreshJobs         accountRefreshJobs
	accountImportLocks         accountOperationLocks
	accountRepairJobs          accountRefreshJobs
	codexAuthJobs              codexAuthBatchJobs
	quotaRefreshInterval       atomic.Int64
	quotaRefreshChanged        chan struct{}
	quotaProbes                chan quotaProbe
	quotaProbeLocks            accountOperationLocks
	accountOAuthLocks          accountOperationLocks
	accountLoginSessionFactory func(string, int) (*registerSession, error)
	accountLoginClientFactory  func(context.Context, Account) (*UpstreamClient, error)
	oauthLogin                 *oauthLoginManager
	logSvc                     *logService
	register                   *registerService
}

func NewServer(root string) (*Server, error) {
	root, _ = filepath.Abs(root)
	cfg, err := loadConfig(filepath.Join(root, "config.json"))
	if err != nil {
		return nil, err
	}
	if err := prepareDeploymentConfig(root, &cfg); err != nil {
		return nil, err
	}
	if raw, ok := cfg.Extra["image_storage"]; ok {
		if _, err := parseImageStorageSettings(raw); err != nil {
			return nil, fmt.Errorf("invalid image_storage config: %w", err)
		}
	}
	if cfg.RefreshAccountIntervalMinute <= 0 {
		cfg.RefreshAccountIntervalMinute = int(defaultAccountRefreshInterval / time.Minute)
	}
	cfg.ImageAccountRetries = max(0, cfg.ImageAccountRetries)
	if cfg.ImageUploadTimeoutSecs <= 0 {
		cfg.ImageUploadTimeoutSecs = defaultImageUploadSeconds
	}
	if cfg.ImagePollTimeoutSecs <= 0 {
		cfg.ImagePollTimeoutSecs = defaultImagePollSeconds
	}
	if cfg.ImagePollIntervalSecs <= 0 {
		cfg.ImagePollIntervalSecs = 4
	}
	if cfg.ImagePollInitialWaitSecs < 0 {
		cfg.ImagePollInitialWaitSecs = 0
	}
	if cfg.ImageAccountConcurrency <= 0 {
		cfg.ImageAccountConcurrency = 3
	}
	if cfg.AIReview == nil {
		cfg.AIReview = map[string]any{"enabled": false}
	}
	s := &Server{root: root, dataDir: filepath.Join(root, "data"), imagesDir: filepath.Join(root, "data", "images"), webDist: filepath.Join(root, "web_dist"), cfg: cfg, callStarts: map[string]callStart{}, taskCancels: map[imageTaskKey]context.CancelFunc{}}
	s.accountPool = newAccountPool(&s.cfg)
	if err := os.MkdirAll(s.imagesDir, 0755); err != nil {
		return nil, err
	}
	s.store, err = OpenStore(s.dataDir)
	if err != nil {
		return nil, err
	}
	s.logSvc = newLogService(s.dataDir)
	s.logSvc.store = s.store
	s.register = newRegisterService(s.dataDir, s.store)
	if s.register.initErr != nil {
		s.store.Close()
		return nil, s.register.initErr
	}
	s.register.server = s
	s.quotaProbes = make(chan quotaProbe, 128)
	s.initImageSync()
	if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
		s.store.Close()
		return nil, fmt.Errorf("restore incomplete registration states: %w", err)
	}
	if err := s.recoverUnfinishedTasks(); err != nil {
		s.store.Close()
		return nil, err
	}
	s.mux = http.NewServeMux()
	s.routes()
	s.maybeStartRegister()
	s.startBackground()
	return s, nil
}

func (s *Server) startBackground() {
	ctx, stop := context.WithCancel(context.Background())
	s.stopBackground = stop
	s.backgroundDone = make(chan struct{})
	s.quotaRefreshChanged = make(chan struct{}, 1)
	s.setAccountQuotaRefreshInterval(s.cfg.RefreshAccountIntervalMinute)
	var syncWorkers sync.WaitGroup
	for range 2 {
		syncWorkers.Go(func() { s.runQuotaProbes(ctx) })
	}
	syncWorkers.Go(func() { s.runRegisterMailboxCleanup(ctx) })
	if s.imageSyncWake != nil {
		for range 2 {
			syncWorkers.Go(func() { s.runImageSync(ctx) })
		}
	}
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		s.runAccountQuotaWatcher(ctx, nil, s.refreshWatchedQuota)
	}()
	go func() {
		defer close(s.backgroundDone)
		s.runMaintenance(ctx)
		<-watcherDone
		syncWorkers.Wait()
	}()
}

// Shutdown is called after the HTTP listener has drained. Keep storage open
// until the workers have finished their last updates and quota refunds.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.stopBackground != nil {
		s.stopBackground()
	}
	if err := s.ShutdownImageTasks(ctx); err != nil {
		return err
	}
	if s.backgroundDone != nil {
		select {
		case <-s.backgroundDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.store.Close()
}

func loadConfig(path string) (Config, error) {
	var raw map[string]any
	if err := ensureNotDir(path); err != nil {
		return Config{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Config{}, err
		}
		raw = map[string]any{}
	} else {
		if err := json.Unmarshal(b, &raw); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	cfg := Config{ImageAccountRetries: 2, ImageCandidateLimit: defaultImageCandidateLimit, ImageResultTimeoutSecs: defaultImageResultSeconds, ImageBatchConcurrency: defaultImageBatchConcurrency}
	if b, _ := json.Marshal(raw); len(b) > 0 {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return Config{}, fmt.Errorf("decode config %s: %w", path, err)
		}
	}
	// The legacy field counted retries, not the first candidate.
	if _, configured := raw["image_candidate_limit"]; !configured {
		if retries, ok := raw["image_preflight_retries"]; ok {
			cfg.ImageCandidateLimit = 1 + min(maxImageCandidateLimit-1, max(0, intAny(retries, defaultImageCandidateLimit-1)))
		} else if cfg.ImageAccountRetries == 0 {
			cfg.ImageCandidateLimit = 1
		}
	}
	delete(raw, "image_preflight_retries")
	cfg.ImageCandidateLimit = imageCandidateLimit(cfg.ImageCandidateLimit)
	cfg.ImageSuccessCooldownSecs = min(86400, max(0, cfg.ImageSuccessCooldownSecs))
	cfg.ImageQueueTimeoutSecs = min(86400, max(0, cfg.ImageQueueTimeoutSecs))
	cfg.ImageResultTimeoutSecs = imageResultSeconds(cfg.ImageResultTimeoutSecs)
	cfg.ImageBatchConcurrency = imageBatchLimit(cfg.ImageBatchConcurrency)
	cfg.Extra = raw
	cfg.AuthKey, err = readDeploymentAuthKey(filepath.Dir(path))
	if err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (s *Server) saveConfig() error {
	m := s.configMap(true)
	return writeBusinessConfig(filepath.Join(s.root, "config.json"), m)
}

func (s *Server) configMap(includeSecrets bool) map[string]any {
	m := map[string]any{}
	for k, v := range s.cfg.Extra {
		if !isDeploymentConfigKey(k) && !isRemovedSetting(k) {
			m[k] = v
		}
	}
	if !includeSecrets {
		delete(m, "sentinel_solver_key")
	}
	m["refresh_account_interval_minute"] = s.cfg.RefreshAccountIntervalMinute
	m["log_retention_days"] = s.cfg.LogRetentionDays
	m["image_account_remote_preflight"] = s.cfg.remoteImagePreflight()
	m["image_success_cooldown_secs"] = s.cfg.ImageSuccessCooldownSecs
	m["image_candidate_limit"] = imageCandidateLimit(s.cfg.ImageCandidateLimit)
	m["image_account_retries"] = s.cfg.ImageAccountRetries
	m["image_queue_timeout_secs"] = s.cfg.ImageQueueTimeoutSecs
	m["image_result_timeout_secs"] = imageResultSeconds(s.cfg.ImageResultTimeoutSecs)
	m["image_batch_concurrency"] = imageBatchLimit(s.cfg.ImageBatchConcurrency)
	m["image_poll_timeout_secs"] = s.cfg.ImagePollTimeoutSecs
	m["image_upload_timeout_secs"] = s.cfg.ImageUploadTimeoutSecs
	m["image_poll_interval_secs"] = s.cfg.ImagePollIntervalSecs
	m["image_poll_initial_wait_secs"] = s.cfg.ImagePollInitialWaitSecs
	m["auto_remove_rate_limited_accounts"] = s.cfg.AutoRemoveRateLimitedAccounts
	m["auto_remove_invalid_accounts"] = s.cfg.AutoRemoveInvalidAccounts
	m["log_levels"] = s.cfg.LogLevels
	m["proxy"] = s.cfg.Proxy
	m["base_url"] = s.cfg.BaseURL
	m["sensitive_words"] = s.cfg.SensitiveWords
	m["global_system_prompt"] = s.cfg.GlobalSystemPrompt
	m["ai_review"] = s.cfg.AIReview
	m["image_account_concurrency"] = s.cfg.ImageAccountConcurrency
	m["image_storage"] = s.configuredImageStorage()
	if _, ok := m["backup"]; !ok {
		m["backup"] = disabledBackupSettings()
	}
	return m
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &traceResponseWriter{ResponseWriter: w, start: time.Now()}
		path := r.URL.Path
		if r.Method == http.MethodOptions {
			path = ""
		}
		r = setRequestTrace(tw, r, newRequestIDForPath(path, tw.start))
		switch path {
		case "/v1/chat/completions", "/v1/responses", "/api/chat/stream":
			// classifyChatTrace starts the trace after decoding the request.
		default:
			tw.beginTrace(r)
		}
		defer func() {
			if tw.traceCtx == nil { // Authentication or JSON decoding failed before classification.
				tw.beginTrace(r)
			}
			status := tw.status
			if status == 0 {
				status = http.StatusOK
			}
			traceLogf(tw.traceCtx, "└─ client response status=%d bytes=%d duration=%s", status, tw.bytes, traceHTTPDuration(tw.start))
		}()
		tw.Header().Set("Access-Control-Allow-Origin", "*")
		tw.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
		tw.Header().Set("Access-Control-Allow-Headers", "Authorization,Content-Type,x-api-key,anthropic-version,X-Request-Id,X-Trace-Id,X-Oneapi-Request-Id")
		tw.Header().Set("Access-Control-Expose-Headers", "X-Request-Id,X-Oneapi-Request-Id")
		if r.Method == http.MethodOptions {
			tw.WriteHeader(204)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
			tw.Header().Set("Cache-Control", "no-store")
		}
		s.mux.ServeHTTP(tw, r)
	})
}

func (s *Server) routes() {
	s.mux.HandleFunc("/auth/login", s.handleLogin)
	s.mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"version": s.version()})
	})
	s.mux.HandleFunc("/api/auth/me", s.handleAuthMe)
	s.mux.HandleFunc("/api/auth/users", s.handleAuthUsers)
	s.mux.HandleFunc("/api/auth/users/", s.handleAuthUserID)
	s.mux.HandleFunc("/api/accounts", s.handleAccounts)
	s.mux.HandleFunc("/api/accounts/oauth/start", s.handleOAuthLoginStart)
	s.mux.HandleFunc("/api/accounts/oauth/finish", s.handleOAuthLoginFinish)
	s.mux.HandleFunc("/api/accounts/health", s.handleAccountHealth)
	s.mux.HandleFunc("/api/accounts/history", s.handleAccountHistory)
	s.mux.HandleFunc("/api/accounts/query", s.handleAccountQuery)
	s.mux.HandleFunc("/api/accounts/selected", s.handleSelectedAccounts)
	s.mux.HandleFunc("/api/accounts/import", s.handleAccountsImport)
	s.mux.Handle("/api/accounts/import/", http.NotFoundHandler())
	s.mux.HandleFunc("/api/accounts/unidentified/", s.handleDeleteUnidentifiedAccount)
	s.mux.HandleFunc("/api/accounts/sends", s.handleRegistrationDelivery)
	// Compatibility alias for clients that already target Sub2API's admin
	// batch-import endpoint. It returns the same Nexora import response.
	s.mux.HandleFunc("/api/v1/admin/accounts/data", s.handleAccountsImport)
	s.mux.HandleFunc("/api/accounts/refresh", s.handleAccountsRefresh)
	s.mux.HandleFunc("/api/accounts/refresh/start", s.handleAccountsRefreshStart)
	s.mux.HandleFunc("/api/accounts/refresh/progress/", s.handleAccountsRefreshProgress)
	s.mux.HandleFunc("/api/accounts/repair/start", s.handleAccountsRepairStart)
	s.mux.HandleFunc("/api/accounts/repair/progress/", s.handleAccountsRepairProgress)
	s.mux.HandleFunc("/api/codex-auth/batch/start", s.handleCodexAuthBatchStart)
	s.mux.HandleFunc("/api/codex-auth/batch/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/import") {
			s.handleWebAuthBatchImport(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/export") {
			s.handleCodexAuthBatchExport(w, r)
			return
		}
		s.handleCodexAuthBatchProgress(w, r)
	})
	s.mux.HandleFunc("/api/accounts/update", s.handleAccountsUpdate)
	s.mux.HandleFunc("/api/accounts/mfa/code", s.handleAccountMFACode)
	s.mux.HandleFunc("/api/accounts/mfa/login", s.handleAccountMFALogin)
	s.mux.HandleFunc("/api/accounts/mfa/setup", s.handleAccountMFASetup)
	s.mux.HandleFunc("/api/account-groups", s.handleAccountGroups)
	s.mux.HandleFunc("/api/account-groups/", s.handleAccountGroupID)
	s.mux.HandleFunc("/api/settings", s.handleSettings)
	s.mux.HandleFunc("/api/image-storage/test", s.handleImageStorageTest)
	s.mux.HandleFunc("/api/image-storage/sync", s.handleImageStorageSync)
	s.mux.HandleFunc("/api/storage/info", s.handleStorageInfo)
	s.mux.HandleFunc("/api/system/status", s.handleSystemStatus)
	s.mux.HandleFunc("/api/transport/status", s.handleSystemStatus)
	s.mux.HandleFunc("/api/proxy", s.handleProxy)
	s.mux.HandleFunc("/api/proxy/view", s.handleProxyView)
	s.mux.HandleFunc("/api/proxy/defaults", s.handleProxyDefaults)
	s.mux.HandleFunc("/api/proxy/groups", s.handleProxyGroups)
	s.mux.HandleFunc("/api/proxy/groups/", s.handleProxyGroupID)
	s.mux.HandleFunc("/api/proxy/groups/test", s.handleProxyGroupTest)
	s.mux.HandleFunc("/api/proxy/nodes/import", s.handleProxyNodeImport)
	s.mux.HandleFunc("/api/proxy/test", s.handleProxyTest)
	s.mux.HandleFunc("/api/logs", s.handleLogs)
	s.mux.HandleFunc("/api/dashboard", s.handleDashboard)
	s.mux.HandleFunc("/api/dashboard/", s.handleDashboard)
	s.mux.HandleFunc("/api/logs/delete", s.handleLogsDelete)
	s.mux.HandleFunc("/api/images", s.handleImages)
	s.mux.HandleFunc("/api/prompts", s.handlePromptLibrary)
	s.mux.HandleFunc("/api/admin/prompt-sources/refresh", s.handlePromptSourcesRefresh)
	s.mux.HandleFunc("/api/admin/prompt-sources/", s.handlePromptSource)
	s.mux.HandleFunc("/api/me/images", s.handleMyImages)
	s.mux.HandleFunc("/api/images/owners", s.handleImageOwners)
	s.mux.HandleFunc("/api/images/delete", s.handleImageDelete)
	s.mux.HandleFunc("/api/images/download/", s.handleImageDownloadSingle)
	s.mux.HandleFunc("/api/images/download", s.handleImageDownload)
	s.mux.HandleFunc("/api/images/tags", s.handleImageTags)
	s.mux.HandleFunc("/api/images/tags/", s.handleImageTagDelete)
	s.mux.HandleFunc("/image-thumbnails/", s.handleThumbnail)
	s.mux.HandleFunc("/api/image-tasks", s.handleImageTasks)
	s.mux.HandleFunc("/api/image-tasks/generations", s.handleImageTaskGeneration)
	s.mux.HandleFunc("/api/image-tasks/edits", s.handleImageTaskEdit)
	s.mux.HandleFunc("/api/image-tasks/cancel", s.handleImageTaskCancel)
	s.mux.HandleFunc("/api/gallery/feed", s.handleGalleryFeed)
	s.mux.HandleFunc("/api/gallery/publish", s.handleGalleryPublish)
	s.mux.HandleFunc("/api/gallery/published/batch", s.handleGalleryPublishedBatch)
	s.mux.HandleFunc("/api/gallery/items/", s.handleGalleryItem)
	s.mux.HandleFunc("/api/gallery/published", s.handleGalleryPublished)
	s.mux.HandleFunc("/api/chat/stream", s.handleChatStream)
	s.mux.HandleFunc("/api/chat/account-types", s.handleChatAccountTypes)
	s.mux.HandleFunc("/api/chat/conversations", s.handleChatConversations)
	s.mux.HandleFunc("/api/chat/conversations/", s.handleChatConversationID)
	s.mux.HandleFunc("/api/cpa/pools", s.handleCPAPools)
	s.mux.HandleFunc("/api/cpa/pools/", s.handleCPAPoolID)
	s.mux.HandleFunc("/api/sub2api/servers", s.handleSub2APIServers)
	s.mux.HandleFunc("/api/sub2api/servers/", s.handleSub2APIServerID)
	s.mux.HandleFunc("/api/register", s.handleRegister)
	s.mux.HandleFunc("/api/register/mihomo/groups", s.handleRegisterMihomo)
	s.mux.HandleFunc("/api/register/mihomo/apply", s.handleRegisterMihomo)
	s.mux.HandleFunc("/api/register/start", s.handleRegisterStart)
	s.mux.HandleFunc("/api/register/stop", s.handleRegisterStop)
	s.mux.HandleFunc("/api/register/reset", s.handleRegisterReset)
	// Registration owns the complete recovery flow as well: password login,
	// email OTP fallback, and MFA completion. Keep the old path as a
	// compatibility alias for older clients, but expose the canonical action
	// under the registration API.
	s.mux.HandleFunc("/api/register/repair", s.handleRegisterRepairAbnormal)
	s.mux.HandleFunc("/api/register/repair-abnormal", s.handleRegisterRepairAbnormal)
	s.mux.HandleFunc("/api/register/outlook-pool/reset", s.handleRegisterOutlookPoolReset)
	s.mux.HandleFunc("/api/register/events", s.handleRegisterEvents)
	s.mux.HandleFunc("/api/backup/test", s.handleBackupDisabled)
	s.mux.HandleFunc("/api/backups", s.handleBackupsDisabled)
	s.mux.HandleFunc("/api/backups/", s.handleBackupDisabled)
	s.mux.HandleFunc("/api/video/metadata", s.handleVideoMetadata)
	s.mux.HandleFunc("/api/video/cover", s.handleVideoCover)
	s.mux.HandleFunc("/v1/models", s.handleV1Models)
	s.mux.HandleFunc("/v1/images/generations", s.handleV1ImagesGenerations)
	s.mux.HandleFunc("/v1/images/edits", s.handleV1ImagesEdits)
	s.mux.HandleFunc("/v1/chat/completions", s.handleV1ChatCompletions)
	s.mux.HandleFunc("/v1/responses", s.handleV1Responses)
	s.mux.HandleFunc("/v1/messages", s.handleV1Messages)
	s.mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		v1NotFound.write(w)
	})
	s.mux.HandleFunc("/images/", s.handleStoredImage)
	s.mux.HandleFunc("/", s.handleWeb)
}

func (s *Server) version() string {
	b, err := os.ReadFile(filepath.Join(s.root, "VERSION"))
	if err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b))
	}
	return "go-0.1.0"
}

func (s *Server) baseURL(r *http.Request) string {
	if strings.TrimSpace(s.cfg.BaseURL) != "" {
		return strings.TrimRight(s.cfg.BaseURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		scheme = strings.Split(xf, ",")[0]
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}
