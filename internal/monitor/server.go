package monitor

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	neturl "net/url"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/backup"
	"easy_proxies/internal/config"
	"easy_proxies/internal/geoip"
	"easy_proxies/internal/importer"
	"golang.org/x/sync/semaphore"
)

//go:embed assets
var embeddedFS embed.FS

var assetContentTypes = map[string]string{
	".css": "text/css; charset=utf-8",
	".js":  "text/javascript; charset=utf-8",
	".svg": "image/svg+xml",
	".png": "image/png",
}

// Session represents a user session with expiration.
type Session struct {
	Token     string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// NodeManager exposes config node CRUD and reload operations.
type NodeManager interface {
	ListConfigNodes(ctx context.Context) ([]config.NodeConfig, error)
	CreateNode(ctx context.Context, node config.NodeConfig) (config.NodeConfig, error)
	UpdateNode(ctx context.Context, name string, node config.NodeConfig) (config.NodeConfig, error)
	DeleteNode(ctx context.Context, name string) error
	TriggerReload(ctx context.Context) error
}

// Sentinel errors for node operations.
var (
	ErrNodeNotFound = errors.New("节点不存在")
	ErrNodeConflict = errors.New("节点名称或端口已存在")
	ErrInvalidNode  = errors.New("无效的节点配置")
)

var allowedProbeTargets = map[string]struct{}{
	"https://www.gstatic.com/generate_204":   {},
	"https://cp.cloudflare.com/generate_204": {},
}

// SubscriptionRefresher interface for subscription manager.
type SubscriptionRefresher interface {
	RefreshNow() error
	Status() SubscriptionStatus
	UpdateConfig(urls []string, enabled bool, interval time.Duration)
	UpdateConfigAndRefresh(urls []string, enabled bool, interval time.Duration) error
}

// SubscriptionScheduleUpdater hot-reloads scheduling and verification policy
// without re-writing config.yaml from a stale config pointer.
type SubscriptionScheduleUpdater interface {
	ApplyScheduleConfig(urls []string, enabled bool, interval time.Duration, test204 bool, siteTargets []string, triggerNow bool)
}

// SubscriptionStatus represents subscription refresh status.
type SubscriptionStatus struct {
	Enabled       bool      `json:"enabled"`
	LastRefresh   time.Time `json:"last_refresh"`
	NextRefresh   time.Time `json:"next_refresh"`
	NodeCount     int       `json:"node_count"`
	LastError     string    `json:"last_error,omitempty"`
	RefreshCount  int       `json:"refresh_count"`
	IsRefreshing  bool      `json:"is_refreshing"`
	NodesModified bool      `json:"nodes_modified"` // True if nodes.txt was modified since last refresh
}

// Server exposes HTTP endpoints for monitoring.
type Server struct {
	cfg               Config
	cfgMu             sync.RWMutex   // 保护动态配置字段
	cfgSrc            *config.Config // 可持久化的配置对象
	pendingModeReload bool           // 存在尚未重载生效的模式切换（用于无 RuntimeConfig 的 fallback）
	mgr    *Manager
	srv    *http.Server
	logger *log.Logger

	// Session management
	sessionMu  sync.RWMutex
	sessions   map[string]*Session
	sessionTTL time.Duration

	// Concurrency control
	probeSem   *semaphore.Weighted
	probeAllMu sync.Mutex
	subOpMu    sync.Mutex // serializes subscription config persistence + scheduler updates

	lifecycleCancel context.CancelFunc
	cleanupDone     chan struct{}
	shutdownMu      sync.Mutex
	shutdownStarted bool
	shutdownDone    chan struct{}
	shutdownErr     error

	subRefresher SubscriptionRefresher
	nodeMgr      NodeManager
	importSvc    ImportService
	backupSvc    *backup.Service
}

// NewServer constructs a server; it can be nil when disabled.
func NewServer(cfg Config, mgr *Manager, logger *log.Logger) *Server {
	if !cfg.Enabled || mgr == nil {
		return nil
	}
	if logger == nil {
		logger = log.Default()
	}

	// Calculate max concurrent probes
	maxConcurrentProbes := int64(runtime.NumCPU() * 4)
	if maxConcurrentProbes < 10 {
		maxConcurrentProbes = 10
	}

	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:             cfg,
		mgr:             mgr,
		logger:          logger,
		sessions:        make(map[string]*Session),
		sessionTTL:      24 * time.Hour,
		probeSem:        semaphore.NewWeighted(maxConcurrentProbes),
		lifecycleCancel: lifecycleCancel,
		cleanupDone:     make(chan struct{}),
		shutdownDone:    make(chan struct{}),
	}

	// Start session cleanup goroutine
	go s.cleanupExpiredSessions(lifecycleCtx)

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/assets/", s.handleAsset)
	mux.HandleFunc("/logo.png", s.handleLogo)
	mux.HandleFunc("/favicon.svg", s.handleFavicon)
	mux.HandleFunc("/api/auth", s.handleAuth)
	mux.HandleFunc("/api/settings", s.withAuth(s.handleSettings))
	mux.HandleFunc("/api/nodes", s.withAuth(s.handleNodes))
	mux.HandleFunc("/api/nodes/config", s.withAuth(s.handleConfigNodes))
	mux.HandleFunc("/api/nodes/config/", s.withAuth(s.handleConfigNodeItem))
	mux.HandleFunc("/api/nodes/probe-all", s.withAuth(s.handleProbeAll))
	mux.HandleFunc("/api/nodes/", s.withAuth(s.handleNodeAction))
	mux.HandleFunc("/api/debug", s.withAuth(s.handleDebug))
	mux.HandleFunc("/api/diagnostics", s.withAuth(s.handleDiagnostics))
	mux.HandleFunc("/api/export", s.withAuth(s.handleExport))
	mux.HandleFunc("/api/data-export/nodes", s.withAuth(s.handleDataExportNodes))
	mux.HandleFunc("/api/data-export/subscriptions", s.withAuth(s.handleDataExportSubscriptions))
	mux.HandleFunc("/api/data-export/tags", s.withAuth(s.handleDataExportTags))
	mux.HandleFunc("/api/backup/local", s.withAuth(s.handleLocalBackup))
	mux.HandleFunc("/api/backup/local/restore", s.withAuth(s.handleLocalRestore))
	mux.HandleFunc("/api/backup/webdav/settings", s.withAuth(s.handleWebDAVSettings))
	mux.HandleFunc("/api/backup/webdav/test", s.withAuth(s.handleWebDAVTest))
	mux.HandleFunc("/api/backup/webdav/files", s.withAuth(s.handleWebDAVFiles))
	mux.HandleFunc("/api/backup/webdav/create", s.withAuth(s.handleWebDAVCreate))
	mux.HandleFunc("/api/backup/webdav/", s.withAuth(s.handleWebDAVFileAction))
	mux.HandleFunc("/api/subscription/status", s.withAuth(s.handleSubscriptionStatus))
	mux.HandleFunc("/api/subscription/refresh", s.withAuth(s.handleSubscriptionRefresh))
	mux.HandleFunc("/api/subscription/config", s.withAuth(s.handleSubscriptionConfig))
	mux.HandleFunc("/api/subscription/delete", s.withAuth(s.handleSubscriptionDelete))
	mux.HandleFunc("/api/reload", s.withAuth(s.handleReload))
	mux.HandleFunc("/api/traffic", s.withAuth(s.handleTraffic))
	mux.HandleFunc("/api/logs", s.withAuth(s.handleLogs))
	mux.HandleFunc("/api/logs/clear", s.withAuth(s.handleLogsClear))
	mux.HandleFunc("/api/import/parse", s.withAuth(s.handleImportParse))
	mux.HandleFunc("/api/chain-profiles", s.withAuth(s.handleChainProfiles))
	mux.HandleFunc("/api/chain-profiles/test", s.withAuth(s.handleChainProfileTest))
	mux.HandleFunc("/api/connectivity/scopes", s.withAuth(s.handleConnectivityScopes))
	mux.HandleFunc("/api/connectivity/jobs/start", s.withAuth(s.handleConnectivityStart))
	mux.HandleFunc("/api/connectivity/jobs/status", s.withAuth(s.handleConnectivityStatus))
	mux.HandleFunc("/api/connectivity/jobs/cancel", s.withAuth(s.handleConnectivityCancel))
	mux.HandleFunc("/api/connectivity/results", s.withAuth(s.handleConnectivityResults))
	mux.HandleFunc("/api/connectivity/history", s.withAuth(s.handleConnectivityHistory))
	mux.HandleFunc("/api/connectivity/ports/preview", s.withAuth(s.handleConnectivityPortPreview))
	mux.HandleFunc("/api/connectivity/ports/apply", s.withAuth(s.handleConnectivityPortApply))
	mux.HandleFunc("/api/import/summary", s.withAuth(s.handleImportSummary))
	mux.HandleFunc("/api/import/sources", s.withAuth(s.handleImportSources))
	mux.HandleFunc("/api/import/", s.withAuth(s.handleImportAction))
	mux.HandleFunc("/api/job-events", s.withAuth(s.handleJobEvents))
	mux.HandleFunc("/api/ui/summary", s.withAuth(s.handleUISummary))
	mux.HandleFunc("/api/ui/nodes", s.withAuth(s.handleUINodes))
	mux.HandleFunc("/api/ui/ports", s.withAuth(s.handleUIPorts))
	mux.HandleFunc("/api/ui/pool-order", s.withAuth(s.handleUIPoolOrder))
	mux.HandleFunc("/api/nodes/all", s.withAuth(s.handleManagedNodesAll))
	mux.HandleFunc("/api/nodes/pool", s.withAuth(s.handleManagedNodesPool))
	mux.HandleFunc("/api/nodes/failed", s.withAuth(s.handleManagedNodesFailed))
	mux.HandleFunc("/api/nodes/order", s.withAuth(s.handleManagedNodesOrder))
	mux.HandleFunc("/api/managed-nodes/", s.withAuth(s.handleManagedNodeAction))
	mux.HandleFunc("/api/ports/status", s.withAuth(s.handlePortsStatus))
	if cfg.PprofEnabled {
		if isLoopbackListen(cfg.Listen) {
			mux.HandleFunc("/debug/pprof/", s.withAuth(pprof.Index))
			mux.HandleFunc("/debug/pprof/cmdline", s.withAuth(pprof.Cmdline))
			mux.HandleFunc("/debug/pprof/profile", s.withAuth(pprof.Profile))
			mux.HandleFunc("/debug/pprof/symbol", s.withAuth(pprof.Symbol))
			mux.HandleFunc("/debug/pprof/trace", s.withAuth(pprof.Trace))
		} else {
			logger.Printf("pprof disabled: management listen address is not loopback")
		}
	}
	s.srv = &http.Server{
		Addr: cfg.Listen, Handler: mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return lifecycleCtx },
	}
	return s
}

func isLoopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

// SetSubscriptionRefresher sets the subscription refresher for API endpoints.
func (s *Server) SetSubscriptionRefresher(sr SubscriptionRefresher) {
	if s != nil {
		s.subRefresher = sr
	}
}

// SetNodeManager enables config-node CRUD endpoints.
func (s *Server) SetNodeManager(nm NodeManager) {
	if s != nil {
		s.nodeMgr = nm
	}
}

// SetImportService sets the import service for import/managed-node endpoints.
func (s *Server) SetImportService(svc ImportService) {
	if s != nil {
		s.importSvc = svc
	}
}

func (s *Server) SetBackupService(svc *backup.Service) {
	if s != nil {
		s.backupSvc = svc
	}
}

// SetConfig binds the persistable config object for settings API.
func (s *Server) SetConfig(cfg *config.Config) {
	if s == nil {
		return
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	// Preserve subscription config from previous cfgSrc if new config has none
	if cfg != nil && s.cfgSrc != nil {
		if len(cfg.Subscriptions) == 0 && len(s.cfgSrc.Subscriptions) > 0 {
			cfg.Subscriptions = s.cfgSrc.Subscriptions
		}
		if cfg.SubscriptionRefresh.Interval == 0 && s.cfgSrc.SubscriptionRefresh.Interval > 0 {
			cfg.SubscriptionRefresh = s.cfgSrc.SubscriptionRefresh
		}
	}
	s.cfgSrc = cfg
	if cfg != nil {
		s.cfg.ExternalIP = cfg.ExternalIP
		s.cfg.ProbeTarget = cfg.Management.ProbeTarget
		s.cfg.SkipCertVerify = cfg.SkipCertVerify
		// Sync proxy credentials based on mode
		if cfg.Mode == "multi-port" || cfg.Mode == "hybrid" {
			s.cfg.ProxyUsername = cfg.MultiPort.Username
			s.cfg.ProxyPassword = cfg.MultiPort.Password
		} else {
			s.cfg.ProxyUsername = cfg.Listener.Username
			s.cfg.ProxyPassword = cfg.Listener.Password
		}
	}
}

// getSettings returns current dynamic settings (thread-safe).
func (s *Server) getSettings() (externalIP, probeTarget string, skipCertVerify bool, logCfg config.LogConfig) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	logCfg = config.LogConfig{}
	if s.cfgSrc != nil {
		logCfg = s.cfgSrc.Log
	}
	return s.cfg.ExternalIP, s.cfg.ProbeTarget, s.cfg.SkipCertVerify, logCfg
}

// updateSettings updates dynamic settings and persists to config file.
func (s *Server) updateSettings(externalIP, probeTarget string, skipCertVerify bool, logCfg *config.LogConfig, geoipEnabled bool) error {
	probeTarget = strings.TrimSpace(probeTarget)
	if probeTarget == "" {
		probeTarget = "https://www.gstatic.com/generate_204"
	}
	if _, ok := allowedProbeTargets[probeTarget]; !ok {
		return fmt.Errorf("探测目标只支持 https://www.gstatic.com/generate_204 或 https://cp.cloudflare.com/generate_204")
	}

	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	s.cfg.ExternalIP = externalIP
	s.cfg.ProbeTarget = probeTarget
	s.cfg.SkipCertVerify = skipCertVerify

	if s.cfgSrc == nil {
		return errors.New("配置存储未初始化")
	}

	s.cfgSrc.ExternalIP = externalIP
	s.cfgSrc.Management.ProbeTarget = probeTarget
	s.cfgSrc.SkipCertVerify = skipCertVerify

	// GeoIP settings
	s.cfgSrc.GeoIP.Enabled = geoipEnabled
	if geoipEnabled && s.cfgSrc.GeoIP.DatabasePath == "" {
		s.cfgSrc.GeoIP.DatabasePath = "./GeoLite2-Country.mmdb"
		s.cfgSrc.GeoIP.AutoUpdateEnabled = true
		s.cfgSrc.GeoIP.AutoUpdateInterval = 24 * time.Hour
	}

	if logCfg != nil {
		s.cfgSrc.Log.Output = logCfg.Output
		if logCfg.MaxSize > 0 {
			s.cfgSrc.Log.MaxSize = logCfg.MaxSize
		}
		if logCfg.MaxBackups > 0 {
			s.cfgSrc.Log.MaxBackups = logCfg.MaxBackups
		}
		if logCfg.MaxAge > 0 {
			s.cfgSrc.Log.MaxAge = logCfg.MaxAge
		}
		s.cfgSrc.Log.Compress = logCfg.Compress
	}

	if err := s.cfgSrc.SaveSettings(); err != nil {
		return fmt.Errorf("保存配置失败: %w", err)
	}
	return nil
}

// Start binds the listen address and serves the HTTP server in the background.
func (s *Server) Start(ctx context.Context) error {
	if s == nil || s.srv == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	listener, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen monitor server on %s: %w", s.cfg.Listen, err)
	}
	go func() {
		if err := s.srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("❌ Monitor server error: %v", err)
		}
	}()
	s.logger.Printf("✅ Monitor server started on http://%s", s.cfg.Listen)

	go func() {
		select {
		case <-ctx.Done():
		case <-s.cleanupDone:
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(shutdownCtx)
	}()
	return nil
}

// Shutdown stops the server gracefully.
func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil || s.srv == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.shutdownMu.Lock()
	if s.shutdownDone == nil {
		s.shutdownDone = make(chan struct{})
	}
	if s.cleanupDone == nil {
		s.cleanupDone = make(chan struct{})
		close(s.cleanupDone)
	}
	if s.shutdownStarted {
		done := s.shutdownDone
		s.shutdownMu.Unlock()
		select {
		case <-done:
			s.shutdownMu.Lock()
			err := s.shutdownErr
			s.shutdownMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.shutdownStarted = true
	done := s.shutdownDone
	s.shutdownMu.Unlock()

	if s.lifecycleCancel != nil {
		s.lifecycleCancel()
	}
	err := s.srv.Shutdown(ctx)
	if err != nil {
		// Shutdown does not interrupt active handlers. Force-close the
		// server once the caller's bounded grace period expires.
		_ = s.srv.Close()
	}
	<-s.cleanupDone
	s.shutdownMu.Lock()
	s.shutdownErr = err
	close(done)
	s.shutdownMu.Unlock()
	return err
}

// Close immediately closes listeners and active HTTP connections.
func (s *Server) Close() error {
	if s == nil || s.srv == nil {
		return nil
	}
	if s.lifecycleCancel != nil {
		s.lifecycleCancel()
	}
	return s.srv.Close()
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := embeddedFS.ReadFile("assets/index.html")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/assets/")
	contentType, ok := assetContentTypes[path.Ext(name)]
	if !ok || !fs.ValidPath(name) {
		http.NotFound(w, r)
		return
	}
	data, err := embeddedFS.ReadFile("assets/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (s *Server) handleLogo(w http.ResponseWriter, r *http.Request) {
	data, err := embeddedFS.ReadFile("assets/logo.png")
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	data, err := embeddedFS.ReadFile("assets/favicon.svg")
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	// 只返回初始检查通过的可用节点
	filtered := s.mgr.SnapshotFiltered(true)
	allNodes := s.mgr.Snapshot()
	totalNodes := len(allNodes)

	// Calculate region statistics
	regionStats := make(map[string]int)
	regionHealthy := make(map[string]int)
	for _, snap := range allNodes {
		region := snap.Region
		if region == "" {
			region = "other"
		}
		regionStats[region]++
		// Count healthy nodes per region
		if snap.InitialCheckDone && snap.Available && !snap.Blacklisted {
			regionHealthy[region]++
		}
	}

	payload := map[string]any{
		"nodes":          filtered,
		"total_nodes":    totalNodes,
		"region_stats":   regionStats,
		"region_healthy": regionHealthy,
	}
	writeJSON(w, payload)
}

func (s *Server) handleDebug(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	snapshots := s.mgr.Snapshot()
	var totalCalls, totalSuccess int64
	debugNodes := make([]map[string]any, 0, len(snapshots))
	for _, snap := range snapshots {
		totalCalls += snap.SuccessCount + int64(snap.FailureCount)
		totalSuccess += snap.SuccessCount
		debugNodes = append(debugNodes, map[string]any{
			"tag":                snap.Tag,
			"name":               snap.Name,
			"mode":               snap.Mode,
			"port":               snap.Port,
			"failure_count":      snap.FailureCount,
			"success_count":      snap.SuccessCount,
			"active_connections": snap.ActiveConnections,
			"last_latency_ms":    snap.LastLatencyMs,
			"last_success":       snap.LastSuccess,
			"last_failure":       snap.LastFailure,
			"last_error":         snap.LastError,
			"blacklisted":        snap.Blacklisted,
			"timeline":           snap.Timeline,
		})
	}
	var successRate float64
	if totalCalls > 0 {
		successRate = float64(totalSuccess) / float64(totalCalls) * 100
	}
	writeJSON(w, map[string]any{
		"nodes":         debugNodes,
		"total_calls":   totalCalls,
		"total_success": totalSuccess,
		"success_rate":  successRate,
	})
}

func (s *Server) handleNodeAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/nodes/"), "/")
	if len(parts) < 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	tag := parts[0]
	if tag == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	switch action {
	case "probe":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		latency, err := s.mgr.Probe(ctx, tag)
		if err != nil {
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		latencyMs := latency.Milliseconds()
		if latencyMs == 0 && latency > 0 {
			latencyMs = 1 // Round up sub-millisecond latencies to 1ms
		}
		writeJSON(w, map[string]any{"message": "探测成功", "latency_ms": latencyMs})
	case "release":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := s.mgr.Release(tag); err != nil {
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"message": "已解除拉黑"})
	case "blacklist":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Duration string `json:"duration"` // e.g. "1h", "24h", "30m"
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Duration == "" {
			req.Duration = "24h"
		}
		duration, err := time.ParseDuration(req.Duration)
		if err != nil || duration <= 0 {
			duration = 24 * time.Hour
		}
		if err := s.mgr.ManualBlacklist(tag, duration); err != nil {
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"message": fmt.Sprintf("已拉黑 %s", duration)})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// handleProbeAll probes all nodes in batches and returns results via SSE
func (s *Server) handleProbeAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.probeAllMu.TryLock() {
		http.Error(w, "batch probe already in progress", http.StatusConflict)
		return
	}
	defer s.probeAllMu.Unlock()

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	// Get all nodes
	snapshots := s.mgr.Snapshot()
	total := len(snapshots)
	if total == 0 {
		emptyData, _ := json.Marshal(map[string]any{"type": "complete", "total": 0, "success": 0, "failed": 0})
		fmt.Fprintf(w, "data: %s\n\n", emptyData)
		flusher.Flush()
		return
	}

	// Send start event
	startData, _ := json.Marshal(map[string]any{"type": "start", "total": total})
	fmt.Fprintf(w, "data: %s\n\n", startData)
	flusher.Flush()

	// Create context with timeout
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	// Probe all nodes with semaphore control
	type probeResult struct {
		tag     string
		name    string
		latency int64
		err     string
	}
	results := make(chan probeResult, total)
	jobs := make(chan Snapshot, total)
	workerCount := int(runtime.NumCPU() * 4)
	if workerCount < 10 {
		workerCount = 10
	}
	if workerCount > 32 {
		workerCount = 32
	}
	if workerCount > total {
		workerCount = total
	}
	var wg sync.WaitGroup
	probe := func(snap Snapshot) {
		if err := s.probeSem.Acquire(ctx, 1); err != nil {
			results <- probeResult{tag: snap.Tag, name: snap.Name, err: "probe cancelled: " + err.Error()}
			return
		}
		defer s.probeSem.Release(1)
		probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
		defer probeCancel()
		latency, err := s.mgr.Probe(probeCtx, snap.Tag)
		if err != nil {
			results <- probeResult{tag: snap.Tag, name: snap.Name, latency: -1, err: err.Error()}
			return
		}
		results <- probeResult{tag: snap.Tag, name: snap.Name, latency: latency.Milliseconds()}
	}
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for snap := range jobs {
				if ctx.Err() != nil {
					return
				}
				probe(snap)
			}
		}()
	}
	for _, snap := range snapshots {
		jobs <- snap
	}
	close(jobs)
	go func() {
		wg.Wait()
		close(results)
	}()

	// Collect results
	successCount := 0
	failedCount := 0
	count := 0

	for result := range results {
		count++
		if result.err != "" {
			failedCount++
		} else {
			successCount++
		}

		status := "success"
		if result.err != "" {
			status = "error"
		}

		eventPayload := map[string]any{
			"type":     "progress",
			"tag":      result.tag,
			"name":     result.name,
			"latency":  result.latency,
			"status":   status,
			"error":    result.err,
			"current":  count,
			"total":    total,
			"progress": float64(count) / float64(total) * 100,
		}
		eventData, _ := json.Marshal(eventPayload)
		fmt.Fprintf(w, "data: %s\n\n", eventData)
		flusher.Flush()
	}

	// Send complete event
	completeData, _ := json.Marshal(map[string]any{"type": "complete", "total": total, "success": successCount, "failed": failedCount})
	fmt.Fprintf(w, "data: %s\n\n", completeData)
	flusher.Flush()
}

func writeJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// withAuth 认证中间件，如果配置了密码则需要验证
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 如果没有配置密码，直接放行
		if s.cfg.Password == "" {
			next(w, r)
			return
		}

		// 检查 Cookie 中的 session token
		cookie, err := r.Cookie("session_token")
		if err == nil && s.validateSession(cookie.Value) {
			next(w, r)
			return
		}

		// 检查 Authorization header (Bearer token)
		authHeader := r.Header.Get("Authorization")
		if authHeader != "" {
			token := strings.TrimPrefix(authHeader, "Bearer ")
			if s.validateSession(token) {
				next(w, r)
				return
			}
		}

		// 未授权
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]any{"error": "未授权，请先登录"})
	}
}

// handleAuth 处理登录认证
func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	// 如果没有配置密码，直接返回成功（不需要token）
	if s.cfg.Password == "" {
		writeJSON(w, map[string]any{"message": "无需密码", "no_password": true})
		return
	}

	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Password string `json:"password"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "请求格式错误"})
		return
	}

	// 使用 constant-time 比较防止时序攻击
	if !secureCompareStrings(req.Password, s.cfg.Password) {
		// 添加随机延迟防止暴力破解
		time.Sleep(time.Duration(100+mathrand.Intn(200)) * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]any{"error": "密码错误"})
		return
	}

	// 创建新会话
	session, err := s.createSession()
	if err != nil {
		s.logger.Printf("Failed to create session: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": "服务器错误"})
		return
	}

	// 设置 HttpOnly Cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    session.Token,
		Path:     "/",
		HttpOnly: true,
		Secure:   false, // 生产环境应启用 HTTPS 并设为 true
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(s.sessionTTL.Seconds()),
	})

	writeJSON(w, map[string]any{
		"message": "登录成功",
		"token":   session.Token,
	})
}

// handleExport 导出所有可用代理池节点的代理 URI，每行一个。
// query 参数:
//   - scheme=http   (默认)
//   - scheme=socks5
//   - scheme=all    (同时导出 HTTP 和 SOCKS5)
//
// 在 pool/hybrid 模式下，还会导出 Pool 代理池入口和 GeoIP 分区路由入口。
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	scheme := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scheme")))
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "socks5" && scheme != "all" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "invalid scheme, use http/socks5/all"})
		return
	}

	// 只导出初始检查通过的可用节点
	snapshots := s.mgr.SnapshotFiltered(true)
	var lines []string

	seen := make(map[string]bool)

	// 读取运行模式和监听配置
	s.cfgMu.RLock()
	mode := ""
	var listenerCfg config.ListenerConfig
	var geoipCfg config.GeoIPConfig
	if s.cfgSrc != nil {
		mode = s.cfgSrc.Mode
		listenerCfg = s.cfgSrc.Listener
		geoipCfg = s.cfgSrc.GeoIP
	}
	s.cfgMu.RUnlock()

	// Pool 代理池入口（pool 或 hybrid 模式）
	if (mode == "pool" || mode == "hybrid") && listenerCfg.Port > 0 {
		poolAddr := listenerCfg.Address
		if poolAddr == "" || poolAddr == "0.0.0.0" || poolAddr == "::" {
			if extIP, _, _, _ := s.getSettings(); extIP != "" {
				poolAddr = extIP
			}
		}
		var poolAuth string
		if listenerCfg.Username != "" && listenerCfg.Password != "" {
			poolAuth = fmt.Sprintf("%s:%s@", listenerCfg.Username, listenerCfg.Password)
		}
		lines = append(lines, "# Pool 代理池入口")
		poolHTTP := fmt.Sprintf("http://%s%s:%d", poolAuth, poolAddr, listenerCfg.Port)
		poolSocks := fmt.Sprintf("socks5://%s%s:%d", poolAuth, poolAddr, listenerCfg.Port)
		switch scheme {
		case "http":
			lines = append(lines, poolHTTP)
			seen[poolHTTP] = true
		case "socks5":
			lines = append(lines, poolSocks)
			seen[poolSocks] = true
		case "all":
			lines = append(lines, poolHTTP)
			seen[poolHTTP] = true
			lines = append(lines, poolSocks)
			seen[poolSocks] = true
		}
	}

	// GeoIP 分区路由入口
	if geoipCfg.Enabled && geoipCfg.Port > 0 {
		geoAddr := geoipCfg.Listen
		if geoAddr == "" || geoAddr == "0.0.0.0" || geoAddr == "::" {
			if extIP, _, _, _ := s.getSettings(); extIP != "" {
				geoAddr = extIP
			}
		}
		var geoAuth string
		if listenerCfg.Username != "" && listenerCfg.Password != "" {
			geoAuth = fmt.Sprintf("%s:%s@", listenerCfg.Username, listenerCfg.Password)
		}
		regions := geoip.AllRegions()
		var pathParts []string
		for _, r := range regions {
			if r != "other" {
				pathParts = append(pathParts, fmt.Sprintf("/%s/", r))
			}
		}
		lines = append(lines, fmt.Sprintf("# GeoIP 分区路由入口 (支持路径: %s)", strings.Join(pathParts, " ")))
		// GeoIP 路由仅支持 HTTP
		geoURI := fmt.Sprintf("http://%s%s:%d", geoAuth, geoAddr, geoipCfg.Port)
		if !seen[geoURI] {
			lines = append(lines, geoURI)
			seen[geoURI] = true
		}
	}

	// Multi-port 独立节点
	if len(snapshots) > 0 && (mode == "hybrid" || mode == "multi-port" || mode == "") {
		lines = append(lines, "# Multi-port 独立节点")
	}
	for _, snap := range snapshots {
		// 只导出有监听地址和端口的节点
		if snap.ListenAddress == "" || snap.Port == 0 {
			continue
		}

		listenAddr := snap.ListenAddress
		if listenAddr == "0.0.0.0" || listenAddr == "::" {
			if extIP, _, _, _ := s.getSettings(); extIP != "" {
				listenAddr = extIP
			}
		}

		var authPart string
		if s.cfg.ProxyUsername != "" && s.cfg.ProxyPassword != "" {
			authPart = fmt.Sprintf("%s:%s@", s.cfg.ProxyUsername, s.cfg.ProxyPassword)
		}
		httpURI := fmt.Sprintf("http://%s%s:%d", authPart, listenAddr, snap.Port)
		socksURI := fmt.Sprintf("socks5://%s%s:%d", authPart, listenAddr, snap.Port)

		switch scheme {
		case "http":
			if !seen[httpURI] {
				lines = append(lines, httpURI)
				seen[httpURI] = true
			}
		case "socks5":
			if !seen[socksURI] {
				lines = append(lines, socksURI)
				seen[socksURI] = true
			}
		case "all":
			if !seen[httpURI] {
				lines = append(lines, httpURI)
				seen[httpURI] = true
			}
			if !seen[socksURI] {
				lines = append(lines, socksURI)
				seen[socksURI] = true
			}
		}
	}

	// 返回纯文本，每行一个 URI
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	filename := "proxy_pool.txt"
	if scheme == "socks5" {
		filename = "proxy_pool_socks5.txt"
	} else if scheme == "all" {
		filename = "proxy_pool_all.txt"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	_, _ = w.Write([]byte(strings.Join(lines, "\n")))
}

// handleSettings handles GET/PUT for dynamic settings (external_ip, probe_target, skip_cert_verify, log).
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		extIP, probeTarget, skipCertVerify, logCfg := s.getSettings()

		// Read full config for extended fields
		s.cfgMu.RLock()
		cfg := s.cfgSrc
		s.cfgMu.RUnlock()

		resp := map[string]any{
			"external_ip":      extIP,
			"probe_target":     probeTarget,
			"skip_cert_verify": skipCertVerify,
			"log": map[string]any{
				"output":      logCfg.Output,
				"file":        logCfg.File,
				"max_size":    logCfg.MaxSize,
				"max_backups": logCfg.MaxBackups,
				"max_age":     logCfg.MaxAge,
				"compress":    logCfg.Compress,
			},
			"geoip": map[string]any{
				"enabled":              false,
				"database_path":        "",
				"listen":               "",
				"port":                 0,
				"auto_update_enabled":  false,
				"auto_update_interval": "",
			},
		}
		if cfg != nil {
			resp["mode"] = cfg.Mode
			resp["listener"] = map[string]any{
				"address":  cfg.Listener.Address,
				"port":     cfg.Listener.Port,
				"username": cfg.Listener.Username,
				"password": cfg.Listener.Password,
			}
			resp["multi_port"] = map[string]any{
				"address":   cfg.MultiPort.Address,
				"base_port": cfg.MultiPort.BasePort,
				"username":  cfg.MultiPort.Username,
				"password":  cfg.MultiPort.Password,
			}
			resp["pool"] = map[string]any{
				"mode":               cfg.Pool.Mode,
				"failure_threshold":  cfg.Pool.FailureThreshold,
				"blacklist_duration": cfg.Pool.BlacklistDuration.String(),
				"rotation_interval":  cfg.Pool.RotationInterval.String(),
			}
			resp["management"] = map[string]any{
				"listen":   cfg.Management.Listen,
				"password": cfg.Management.Password,
			}
			resp["geoip"] = map[string]any{
				"enabled":              cfg.GeoIP.Enabled,
				"database_path":        cfg.GeoIP.DatabasePath,
				"listen":               cfg.GeoIP.Listen,
				"port":                 cfg.GeoIP.Port,
				"auto_update_enabled":  cfg.GeoIP.AutoUpdateEnabled,
				"auto_update_interval": cfg.GeoIP.AutoUpdateInterval.String(),
			}
		}
		writeJSON(w, resp)
	case http.MethodPut:
		var req struct {
			ExternalIP     string `json:"external_ip"`
			ProbeTarget    string `json:"probe_target"`
			SkipCertVerify bool   `json:"skip_cert_verify"`
			Mode           string `json:"mode,omitempty"`
			Listener       *struct {
				Address  string `json:"address"`
				Port     uint16 `json:"port"`
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"listener,omitempty"`
			MultiPort *struct {
				Address  string `json:"address"`
				BasePort uint16 `json:"base_port"`
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"multi_port,omitempty"`
			Pool *struct {
				Mode              string `json:"mode"`
				FailureThreshold  int    `json:"failure_threshold"`
				BlacklistDuration string `json:"blacklist_duration"`
				RotationInterval  string `json:"rotation_interval"`
			} `json:"pool,omitempty"`
			Management *struct {
				Listen   string `json:"listen"`
				Password string `json:"password"`
			} `json:"management,omitempty"`
			Log *struct {
				Output     string `json:"output"`
				MaxSize    int    `json:"max_size"`
				MaxBackups int    `json:"max_backups"`
				MaxAge     int    `json:"max_age"`
				Compress   bool   `json:"compress"`
			} `json:"log"`
			GeoIP *struct {
				Enabled            bool   `json:"enabled"`
				DatabasePath       string `json:"database_path"`
				Listen             string `json:"listen"`
				Port               uint16 `json:"port"`
				AutoUpdateEnabled  bool   `json:"auto_update_enabled"`
				AutoUpdateInterval string `json:"auto_update_interval"`
			} `json:"geoip"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误"})
			return
		}

		extIP := strings.TrimSpace(req.ExternalIP)
		probeTarget := strings.TrimSpace(req.ProbeTarget)
		normalizedMode := ""
		if strings.TrimSpace(req.Mode) != "" {
			var modeErr error
			normalizedMode, modeErr = config.NormalizeMode(req.Mode)
			if modeErr != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": modeErr.Error()})
				return
			}
		}

		var logCfg *config.LogConfig
		if req.Log != nil {
			logCfg = &config.LogConfig{
				Output:     req.Log.Output,
				MaxSize:    req.Log.MaxSize,
				MaxBackups: req.Log.MaxBackups,
				MaxAge:     req.Log.MaxAge,
				Compress:   req.Log.Compress,
			}
		}

		if err := s.updateSettings(extIP, probeTarget, req.SkipCertVerify, logCfg, req.GeoIP != nil && req.GeoIP.Enabled); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}

		// Update extended settings
		var cfgSnapshot *config.Config
		pendingModeReload := false
		s.cfgMu.Lock()
		if s.cfgSrc != nil {
			if normalizedMode != "" && s.cfgSrc.Mode != normalizedMode {
				s.cfgSrc.Mode = normalizedMode
				s.pendingModeReload = true
			}
			pendingModeReload = s.pendingModeReload
			if req.Listener != nil {
				s.cfgSrc.Listener.Address = req.Listener.Address
				s.cfgSrc.Listener.Port = req.Listener.Port
				s.cfgSrc.Listener.Username = req.Listener.Username
				s.cfgSrc.Listener.Password = req.Listener.Password
			}
			if req.MultiPort != nil {
				s.cfgSrc.MultiPort.Address = req.MultiPort.Address
				s.cfgSrc.MultiPort.BasePort = req.MultiPort.BasePort
				s.cfgSrc.MultiPort.Username = req.MultiPort.Username
				s.cfgSrc.MultiPort.Password = req.MultiPort.Password
			}
			if req.Pool != nil {
				s.cfgSrc.Pool.Mode = req.Pool.Mode
				s.cfgSrc.Pool.FailureThreshold = req.Pool.FailureThreshold
				if req.Pool.BlacklistDuration != "" {
					if d, err := time.ParseDuration(req.Pool.BlacklistDuration); err == nil {
						s.cfgSrc.Pool.BlacklistDuration = d
					}
				}
				if req.Pool.RotationInterval != "" {
					if d, err := time.ParseDuration(req.Pool.RotationInterval); err == nil {
						s.cfgSrc.Pool.RotationInterval = d
					}
				}
			}
			if req.Management != nil {
				s.cfgSrc.Management.Listen = req.Management.Listen
				s.cfgSrc.Management.Password = req.Management.Password
			}
			if req.GeoIP != nil {
				s.cfgSrc.GeoIP.DatabasePath = req.GeoIP.DatabasePath
				s.cfgSrc.GeoIP.Listen = req.GeoIP.Listen
				s.cfgSrc.GeoIP.Port = req.GeoIP.Port
				s.cfgSrc.GeoIP.AutoUpdateEnabled = req.GeoIP.AutoUpdateEnabled
				if req.GeoIP.AutoUpdateInterval != "" {
					if d, err := time.ParseDuration(req.GeoIP.AutoUpdateInterval); err == nil {
						s.cfgSrc.GeoIP.AutoUpdateInterval = d
					}
				}
			}
			_ = s.cfgSrc.SaveSettings()
			copied := *s.cfgSrc
			cfgSnapshot = &copied
		}
		s.cfgMu.Unlock()
		// Keep NodeTester's runtime proxy mode aligned with the active sing-box
		// instance until reload completes, while applying immediate probe settings.
		if cfgSnapshot != nil {
			if active := s.activeRuntimeConfig(); active != nil {
				testerCfg := *active
				testerCfg.Management.ProbeTarget = cfgSnapshot.Management.ProbeTarget
				testerCfg.SkipCertVerify = cfgSnapshot.SkipCertVerify
				s.syncImportRuntimeConfig(&testerCfg)
			} else if s.nodeMgr == nil || !pendingModeReload {
				s.syncImportRuntimeConfig(cfgSnapshot)
			}
		}

		writeJSON(w, map[string]any{
			"message":          "设置已保存",
			"external_ip":      extIP,
			"probe_target":     probeTarget,
			"skip_cert_verify": req.SkipCertVerify,
			"need_reload":      true,
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleSubscriptionStatus returns the current subscription refresh status.
func (s *Server) handleSubscriptionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	if s.subRefresher == nil {
		writeJSON(w, map[string]any{
			"enabled": false,
			"message": "订阅刷新未启用",
		})
		return
	}

	status := s.subRefresher.Status()
	writeJSON(w, map[string]any{
		"enabled":        status.Enabled,
		"last_refresh":   status.LastRefresh,
		"next_refresh":   status.NextRefresh,
		"node_count":     status.NodeCount,
		"last_error":     status.LastError,
		"refresh_count":  status.RefreshCount,
		"is_refreshing":  status.IsRefreshing,
		"nodes_modified": status.NodesModified,
	})
}

// handleSubscriptionRefresh triggers an immediate subscription refresh.
func (s *Server) handleSubscriptionRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	if s.subRefresher == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"error": "订阅刷新未启用"})
		return
	}

	if err := s.subRefresher.RefreshNow(); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}

	status := s.subRefresher.Status()
	writeJSON(w, map[string]any{
		"message":    "刷新成功",
		"node_count": status.NodeCount,
	})
}

// handleSubscriptionConfig handles GET/PUT for subscription configuration.
func (s *Server) handleSubscriptionConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.cfgMu.RLock()
		var urls []string
		enabled := true
		interval := (24 * time.Hour).String()
		test204 := true
		var siteTargets []string
		if s.cfgSrc != nil {
			urls = s.cfgSrc.Subscriptions
			enabled = s.cfgSrc.SubscriptionRefresh.Enabled
			if s.cfgSrc.SubscriptionRefresh.Interval > 0 {
				interval = s.cfgSrc.SubscriptionRefresh.Interval.String()
			}
			test204 = s.cfgSrc.SubscriptionRefresh.Test204Enabled()
			siteTargets = append([]string(nil), s.cfgSrc.SubscriptionRefresh.SiteTargets...)
		}
		s.cfgMu.RUnlock()
		// Resolve a display name per URL: prefer the TagPrefix of any
		// ManagedNode imported from that URL, fallback to the host part.
		names := make(map[string]string, len(urls))
		var imported []importer.ManagedNode
		if s.importSvc != nil {
			imported, _ = s.importSvc.ListAll()
		}
		for _, u := range urls {
			name := ""
			for _, n := range imported {
				if n.ImportSource == u && n.TagPrefix != "" {
					name = n.TagPrefix
					break
				}
			}
			if name == "" {
				if parsed, err := neturl.Parse(u); err == nil && parsed.Host != "" {
					name = parsed.Host
				} else {
					name = u
				}
			}
			names[u] = name
		}
		writeJSON(w, map[string]any{
			"subscriptions": urls,
			"names":         names,
			"enabled":       enabled,
			"interval":      interval,
			"test_204":      test204,
			"site_targets":  siteTargets,
		})

	case http.MethodPut:
		var req struct {
			Subscriptions []string `json:"subscriptions"`
			Enabled       bool     `json:"enabled"`
			Interval      string   `json:"interval"` // e.g. "1h", "30m"
			Refresh       *bool    `json:"refresh,omitempty"`
			Test204       *bool    `json:"test_204,omitempty"`
			SiteTargets   []string `json:"site_targets,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误"})
			return
		}

		// Parse interval
		interval := 24 * time.Hour
		if rawInterval := strings.TrimSpace(req.Interval); rawInterval != "" {
			parsed, parseErr := time.ParseDuration(rawInterval)
			if parseErr != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "刷新间隔格式无效"})
				return
			}
			if parsed < 5*time.Minute {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"error": "自动刷新间隔不能少于 5 分钟"})
				return
			}
			interval = parsed
		}

		// Clean URLs
		var cleanURLs []string
		for _, u := range req.Subscriptions {
			u = strings.TrimSpace(u)
			if u != "" {
				cleanURLs = append(cleanURLs, u)
			}
		}

		// Serialize config persistence and scheduler publication so concurrent
		// subscription updates can never publish an older snapshot last.
		s.subOpMu.Lock()
		defer s.subOpMu.Unlock()

		s.cfgMu.RLock()
		currentTest204 := true
		var currentSiteTargets []string
		if s.cfgSrc != nil {
			currentTest204 = s.cfgSrc.SubscriptionRefresh.Test204Enabled()
			currentSiteTargets = append([]string(nil), s.cfgSrc.SubscriptionRefresh.SiteTargets...)
		}
		s.cfgMu.RUnlock()
		if req.Test204 == nil {
			req.Test204 = &currentTest204
		}
		if req.SiteTargets == nil {
			req.SiteTargets = currentSiteTargets
		}
		policy, err := importer.NormalizeVerificationPolicy(req.Test204, req.SiteTargets)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		test204Value := policy.Test204

		// Update in-memory config and persist to disk
		s.cfgMu.Lock()
		if s.cfgSrc != nil {
			s.cfgSrc.Subscriptions = cleanURLs
			s.cfgSrc.SubscriptionRefresh.Enabled = req.Enabled
			s.cfgSrc.SubscriptionRefresh.Interval = interval
			s.cfgSrc.SubscriptionRefresh.Test204 = &test204Value
			s.cfgSrc.SubscriptionRefresh.SiteTargets = append([]string(nil), policy.SiteTargets...)
			// Always persist to disk regardless of subscription manager state
			if err := s.cfgSrc.SaveSettings(); err != nil {
				s.cfgMu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				writeJSON(w, map[string]any{"error": fmt.Sprintf("保存配置失败: %v", err)})
				return
			}
		}
		s.cfgMu.Unlock()

		refreshNow := req.Refresh == nil || *req.Refresh
		// Always sync the scheduler with the updated URLs, interval, enabled flag,
		// and verification policy; refreshNow only controls whether an immediate
		// fetch is also triggered.
		if s.subRefresher != nil {
			if updater, ok := s.subRefresher.(SubscriptionScheduleUpdater); ok {
				updater.ApplyScheduleConfig(cleanURLs, req.Enabled, interval, policy.Test204, policy.SiteTargets, refreshNow)
			} else if refreshNow {
				s.subRefresher.UpdateConfig(cleanURLs, req.Enabled, interval)
			}
		}

		resp := map[string]any{
			"message":       "订阅配置已更新并生效",
			"subscriptions": cleanURLs,
			"enabled":       req.Enabled,
			"interval":      interval.String(),
			"node_count":    0,
			"refresh":       refreshNow,
			"test_204":      policy.Test204,
			"site_targets":  policy.SiteTargets,
		}
		if s.subRefresher != nil {
			status := s.subRefresher.Status()
			resp["node_count"] = status.NodeCount
		}
		writeJSON(w, resp)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleSubscriptionDelete removes a subscription URL from config.yaml and
// purges every imported ManagedNode whose ImportSource matches that URL.
// Pool members get unregistered from sing-box; a single reload is triggered
// after the bulk delete to refresh listeners. Body: {"url": "..."}.
func (s *Server) handleSubscriptionDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]string{"error": "仅支持 POST 请求"})
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "请求格式错误"})
		return
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "url 不能为空"})
		return
	}

	// Serialize with other subscription config mutations.
	s.subOpMu.Lock()
	defer s.subOpMu.Unlock()

	// 1. Drop the URL from cfg.Subscriptions and persist.
	s.cfgMu.Lock()
	found := false
	var remaining []string
	enabled := false
	interval := 24 * time.Hour
	test204 := true
	var siteTargets []string
	if s.cfgSrc != nil {
		for _, u := range s.cfgSrc.Subscriptions {
			if u == target {
				found = true
				continue
			}
			remaining = append(remaining, u)
		}
		s.cfgSrc.Subscriptions = remaining
		enabled = s.cfgSrc.SubscriptionRefresh.Enabled
		if s.cfgSrc.SubscriptionRefresh.Interval > 0 {
			interval = s.cfgSrc.SubscriptionRefresh.Interval
		}
		test204 = s.cfgSrc.SubscriptionRefresh.Test204Enabled()
		siteTargets = append([]string(nil), s.cfgSrc.SubscriptionRefresh.SiteTargets...)
		if err := s.cfgSrc.SaveSettings(); err != nil {
			s.cfgMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": fmt.Sprintf("保存配置失败: %v", err)})
			return
		}
	}
	s.cfgMu.Unlock()

	syncScheduler := func(triggerNow bool) {
		if s.subRefresher == nil {
			return
		}
		if updater, ok := s.subRefresher.(SubscriptionScheduleUpdater); ok {
			updater.ApplyScheduleConfig(remaining, enabled, interval, test204, siteTargets, triggerNow)
		} else {
			_ = s.subRefresher.UpdateConfigAndRefresh(remaining, enabled, interval)
		}
	}

	// 2. Purge managed nodes whose ImportSource matches the URL.
	deleted := 0
	if s.importSvc != nil {
		n, err := s.importSvc.DeleteBySubscription(target)
		if err != nil {
			// Disk config already persisted `remaining`; keep scheduler aligned
			// without kicking off a refresh on an error response.
			syncScheduler(false)
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"error": fmt.Sprintf("删除节点失败: %v", err)})
			return
		}
		deleted = n
	}

	// 3. Re-sync subscription scheduler without overwriting config.yaml.
	syncScheduler(len(remaining) > 0)

	writeJSON(w, map[string]any{
		"message":         "订阅已删除",
		"url":             target,
		"removed":         found,
		"deleted_nodes":   deleted,
		"remaining_count": len(remaining),
	})
}

// nodePayload is the JSON request body for node CRUD operations.
type nodePayload struct {
	Name     string `json:"name"`
	URI      string `json:"uri"`
	Port     uint16 `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func (p nodePayload) toConfig() config.NodeConfig {
	return config.NodeConfig{
		Name:     p.Name,
		URI:      p.URI,
		Port:     p.Port,
		Username: p.Username,
		Password: p.Password,
	}
}

// handleConfigNodes handles GET (list) and POST (create) for config nodes.
func (s *Server) handleConfigNodes(w http.ResponseWriter, r *http.Request) {
	if !s.ensureNodeManager(w) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		nodes, err := s.nodeMgr.ListConfigNodes(r.Context())
		if err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"nodes": nodes})
	case http.MethodPost:
		var payload nodePayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误"})
			return
		}
		node, err := s.nodeMgr.CreateNode(r.Context(), payload.toConfig())
		if err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"node": node, "message": "节点已添加，请点击重载使配置生效"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleConfigNodeItem handles PUT (update) and DELETE for a specific config node.
func (s *Server) handleConfigNodeItem(w http.ResponseWriter, r *http.Request) {
	if !s.ensureNodeManager(w) {
		return
	}

	namePart := strings.TrimPrefix(r.URL.Path, "/api/nodes/config/")
	nodeName, err := neturl.PathUnescape(namePart)
	if err != nil || nodeName == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"error": "节点名称无效"})
		return
	}

	switch r.Method {
	case http.MethodPut:
		var payload nodePayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "请求格式错误"})
			return
		}
		node, err := s.nodeMgr.UpdateNode(r.Context(), nodeName, payload.toConfig())
		if err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"node": node, "message": "节点已更新，请点击重载使配置生效"})
	case http.MethodDelete:
		if err := s.nodeMgr.DeleteNode(r.Context(), nodeName); err != nil {
			s.respondNodeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"message": "节点已删除，请点击重载使配置生效"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleReload triggers a configuration reload.
func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.ensureNodeManager(w) {
		return
	}

	var reloadErr error
	if forced, ok := s.nodeMgr.(interface{ ForceReload(context.Context) error }); ok {
		reloadErr = forced.ForceReload(r.Context())
	} else {
		reloadErr = s.nodeMgr.TriggerReload(r.Context())
	}
	if reloadErr != nil {
		// Re-sync NodeTester from the authoritative active runtime config in case
		// BoxManager rolled back to the previous mode/settings.
		s.syncImportRuntimeConfigFromActive()
		s.respondNodeError(w, reloadErr)
		return
	}
	s.cfgMu.Lock()
	s.pendingModeReload = false
	s.cfgMu.Unlock()
	if err := s.syncImportRuntimeAfterReload(r.Context()); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": fmt.Sprintf("运行核心已重载，但同步节点池端口失败: %v", err)})
		return
	}
	writeJSON(w, map[string]any{
		"message": "重载成功，现有连接已被中断",
	})
}

func (s *Server) activeRuntimeConfig() *config.Config {
	if s == nil || s.nodeMgr == nil {
		return nil
	}
	// When nodeMgr distinguishes active runtime config from mutable pending
	// config, return RuntimeConfig() verbatim (including nil on empty-pool
	// startup) so pending settings never impersonate the active runtime.
	if provider, ok := s.nodeMgr.(interface{ RuntimeConfig() *config.Config }); ok {
		return provider.RuntimeConfig()
	}
	if provider, ok := s.nodeMgr.(interface{ CurrentConfig() *config.Config }); ok {
		if active := provider.CurrentConfig(); active != nil {
			return active
		}
	}
	return nil
}

func (s *Server) syncImportRuntimeConfig(cfg *config.Config) {
	if s == nil || s.importSvc == nil || cfg == nil {
		return
	}
	if updater, ok := s.importSvc.(interface{ UpdateRuntimeConfig(*config.Config) }); ok {
		updater.UpdateRuntimeConfig(cfg)
	}
}

func (s *Server) syncImportRuntimeConfigFromActive() {
	if s == nil || s.importSvc == nil {
		return
	}
	if active := s.activeRuntimeConfig(); active != nil {
		s.syncImportRuntimeConfig(active)
		return
	}
	s.cfgMu.RLock()
	var cfgSnapshot *config.Config
	pending := s.pendingModeReload
	if s.cfgSrc != nil {
		copied := *s.cfgSrc
		cfgSnapshot = &copied
	}
	s.cfgMu.RUnlock()
	if cfgSnapshot != nil && (s.nodeMgr == nil || !pending) {
		s.syncImportRuntimeConfig(cfgSnapshot)
	}
}

func (s *Server) syncImportRuntimeAfterReload(ctx context.Context) error {
	if s == nil || s.importSvc == nil {
		return nil
	}
	s.syncImportRuntimeConfigFromActive()
	if syncer, ok := s.importSvc.(interface{ SyncRuntimePorts(context.Context) error }); ok {
		return syncer.SyncRuntimePorts(ctx)
	}
	return nil
}

func (s *Server) ensureNodeManager(w http.ResponseWriter) bool {
	if s.nodeMgr == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"error": "节点管理未启用"})
		return false
	}
	return true
}

func (s *Server) respondNodeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrNodeNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrNodeConflict), errors.Is(err, ErrInvalidNode):
		status = http.StatusBadRequest
	}
	w.WriteHeader(status)
	writeJSON(w, map[string]any{"error": err.Error()})
}

// handleTraffic streams real-time traffic from sing-box Clash API as SSE.
// Clash API /traffic returns newline-delimited JSON; we convert to SSE for browser EventSource.
func (s *Server) handleTraffic(w http.ResponseWriter, r *http.Request) {
	listen := config.ClashAPIListen()
	if listen == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, map[string]any{"error": "流量统计接口未启用（需设置 EASY_PROXIES_CLASH_API_LISTEN）"})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+listen+"/traffic", nil)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		writeJSON(w, map[string]any{"error": "无法连接到流量统计接口", "details": err.Error()})
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		writeJSON(w, map[string]any{"error": "无法连接到流量统计接口", "details": err.Error()})
		return
	}
	defer resp.Body.Close()

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// Read NDJSON lines from Clash API and forward as SSE
	buf := make([]byte, 4096)
	for {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			// Each chunk may contain one or more JSON lines; forward as-is in SSE data frames
			lines := strings.Split(strings.TrimSpace(string(buf[:n])), "\n")
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				fmt.Fprintf(w, "data: %s\n\n", line)
			}
			flusher.Flush()
		}
		if readErr != nil {
			return
		}
	}
}

// handleLogs returns recent console log content from the in-memory ring buffer.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	content := SharedLogBuffer.Content()
	writeJSON(w, map[string]any{"logs": content})
}

func (s *Server) handleLogsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeJSON(w, map[string]string{"error": "仅支持 POST 请求"})
		return
	}
	SharedLogBuffer.Clear()
	s.logger.Print("logs cleared from WebUI")
	if s.cfgSrc != nil && s.cfgSrc.Log.File != "" {
		_ = os.WriteFile(s.cfgSrc.Log.File, nil, 0644)
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

// Session management functions

// generateSessionToken creates a cryptographically secure random token.
func (s *Server) generateSessionToken() (string, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("failed to generate session token: %w", err)
	}
	return hex.EncodeToString(tokenBytes), nil
}

// createSession creates a new session with expiration.
func (s *Server) createSession() (*Session, error) {
	token, err := s.generateSessionToken()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	session := &Session{
		Token:     token,
		CreatedAt: now,
		ExpiresAt: now.Add(s.sessionTTL),
	}

	s.sessionMu.Lock()
	s.sessions[token] = session
	s.sessionMu.Unlock()

	return session, nil
}

// validateSession checks if a session token is valid and not expired.
func (s *Server) validateSession(token string) bool {
	s.sessionMu.RLock()
	session, exists := s.sessions[token]
	s.sessionMu.RUnlock()

	if !exists {
		return false
	}

	// Check if expired
	if time.Now().After(session.ExpiresAt) {
		s.sessionMu.Lock()
		delete(s.sessions, token)
		s.sessionMu.Unlock()
		return false
	}

	return true
}

// cleanupExpiredSessions periodically removes expired sessions.
func (s *Server) cleanupExpiredSessions(ctx context.Context) {
	defer close(s.cleanupDone)
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now := time.Now()
		s.sessionMu.Lock()
		for token, session := range s.sessions {
			if now.After(session.ExpiresAt) {
				delete(s.sessions, token)
			}
		}
		s.sessionMu.Unlock()
	}
}

// secureCompareStrings performs constant-time string comparison to prevent timing attacks.
func secureCompareStrings(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
