package subscription

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/boxmgr"
	"easy_proxies/internal/builder"
	"easy_proxies/internal/config"
	"easy_proxies/internal/importer"
	"easy_proxies/internal/monitor"
	"easy_proxies/internal/subfetch"
)

// Logger defines logging interface.
type Logger interface {
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
}

// Option configures the Manager.
type Option func(*Manager)

// WithLogger sets a custom logger.
func WithLogger(l Logger) Option {
	return func(m *Manager) { m.logger = l }
}

// Manager handles periodic subscription refresh.
type Manager struct {
	mu          sync.RWMutex
	lifecycleMu sync.Mutex
	loopDone    chan struct{}
	stopped     bool

	baseCfg *config.Config
	boxMgr  *boxmgr.Manager
	logger  Logger

	// Independent schedule snapshot so boxmgr config swaps never leave
	// subscription refresh reading stale policy or overwriting newer settings.
	subscriptions      []string
	autoEnabled        bool
	interval           time.Duration
	test204            bool
	siteTargets        []string
	timeout            time.Duration
	healthCheckTimeout time.Duration
	skipCertVerify     bool

	status          monitor.SubscriptionStatus
	ctx             context.Context
	cancel          context.CancelFunc
	refreshMu       sync.Mutex // prevents concurrent refreshes
	manualRefresh   chan struct{}
	sourceRefresher SourceRefresher

	// Track nodes.txt content hash to detect modifications
	lastSubHash      string    // Hash of nodes.txt content after last subscription refresh
	lastNodesModTime time.Time // Last known modification time of nodes.txt
}

type SourceRefresher interface {
	StartRefreshSources(key string) (string, error)
	StartRefreshSourcesWithPolicy(key string, test204 *bool, siteTargets []string) (string, error)
	GetRefreshJob(jobID string) (importer.SourceRefreshJob, bool)
}

type managedSourceLister interface {
	ListImportSources() ([]importer.ImportSourceSummary, error)
}

const defaultFetchConcurrency = 4

type subscriptionFetchResult struct {
	nodes []config.NodeConfig
	err   error
}

// New creates a SubscriptionManager.
func New(cfg *config.Config, boxMgr *boxmgr.Manager, opts ...Option) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	m := &Manager{
		baseCfg:       cfg,
		boxMgr:        boxMgr,
		ctx:           ctx,
		cancel:        cancel,
		manualRefresh: make(chan struct{}, 1),
	}
	m.snapshotFromConfigLocked(cfg)
	for _, opt := range opts {
		opt(m)
	}
	if m.logger == nil {
		m.logger = defaultLogger{}
	}
	return m
}

func (m *Manager) snapshotFromConfigLocked(cfg *config.Config) {
	if cfg == nil {
		return
	}
	m.subscriptions = append([]string(nil), cfg.Subscriptions...)
	m.autoEnabled = cfg.SubscriptionRefresh.Enabled
	m.interval = cfg.SubscriptionRefresh.Interval
	m.test204 = cfg.SubscriptionRefresh.Test204Enabled()
	m.siteTargets = append([]string(nil), cfg.SubscriptionRefresh.SiteTargets...)
	m.timeout = cfg.SubscriptionRefresh.Timeout
	m.healthCheckTimeout = cfg.SubscriptionRefresh.HealthCheckTimeout
	m.skipCertVerify = cfg.SkipCertVerify
}

func (m *Manager) hasManagedRefreshSources() bool {
	m.mu.RLock()
	refresher := m.sourceRefresher
	m.mu.RUnlock()
	lister, ok := refresher.(managedSourceLister)
	if !ok {
		return false
	}
	sources, err := lister.ListImportSources()
	if err != nil {
		return false
	}
	for _, src := range sources {
		if src.Refreshable {
			return true
		}
	}
	return false
}

// Start begins the periodic refresh loop.
func (m *Manager) Start() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.loopDone != nil {
		return
	}
	if !m.autoEnabled || m.interval <= 0 {
		m.status.Enabled = false
		m.status.NextRefresh = time.Time{}
		m.logger.Infof("subscription refresh disabled")
		return
	}

	m.logger.Infof("starting subscription refresh, interval: %s", m.interval)
	m.startLoopLocked()
}

// Stop stops the periodic refresh.
func (m *Manager) Stop() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	m.stopped = true
	m.status.Enabled = false
	m.status.NextRefresh = time.Time{}
	m.mu.Unlock()
	m.stopLoopLocked()
}

func (m *Manager) startLoopLocked() {
	ctx, manual := m.ctx, m.manualRefresh
	interval := m.interval
	enabled := m.autoEnabled
	if enabled && interval > 0 {
		m.status.Enabled = true
		m.status.NextRefresh = time.Now().Add(interval)
	} else {
		m.status.Enabled = false
		m.status.NextRefresh = time.Time{}
	}
	done := make(chan struct{})
	m.loopDone = done
	go func() {
		defer close(done)
		m.refreshLoop(ctx, manual, interval, enabled)
	}()
}

func (m *Manager) stopLoopLocked() {
	m.mu.RLock()
	cancel, done := m.cancel, m.loopDone
	m.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	m.mu.Lock()
	m.loopDone = nil
	m.mu.Unlock()
}

func (m *Manager) SetSourceRefresher(refresher SourceRefresher) {
	m.mu.Lock()
	m.sourceRefresher = refresher
	m.mu.Unlock()
}

// UpdateConfig hot-reloads subscription URLs and refresh settings without restart.
func (m *Manager) UpdateConfig(urls []string, enabled bool, interval time.Duration) {
	m.updateConfig(urls, enabled, interval, false, false, nil, true, true)
}

// ApplyScheduleConfig hot-reloads schedule settings and verification policy
// without re-saving baseCfg to disk (the HTTP handler already persisted the
// authoritative config). triggerNow controls whether an immediate refresh runs.
func (m *Manager) ApplyScheduleConfig(urls []string, enabled bool, interval time.Duration, test204 bool, siteTargets []string, triggerNow bool) {
	m.updateConfig(urls, enabled, interval, true, test204, siteTargets, triggerNow, false)
}

func (m *Manager) updateConfig(urls []string, enabled bool, interval time.Duration, updatePolicy, test204 bool, siteTargets []string, triggerNow, saveBaseCfg bool) (context.Context, int) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.RLock()
	stopped := m.stopped
	baseCtx, startCount := m.ctx, m.status.RefreshCount
	m.mu.RUnlock()
	if stopped {
		return baseCtx, startCount
	}
	m.stopLoopLocked()
	hasManaged := m.hasManagedRefreshSources()

	m.mu.Lock()
	m.subscriptions = append([]string(nil), urls...)
	m.autoEnabled = enabled
	if interval > 0 {
		m.interval = interval
	}
	if updatePolicy {
		m.test204 = test204
		m.siteTargets = append([]string(nil), siteTargets...)
	}
	if saveBaseCfg && m.baseCfg != nil {
		m.baseCfg.Subscriptions = append([]string(nil), m.subscriptions...)
		m.baseCfg.SubscriptionRefresh.Enabled = m.autoEnabled
		if m.interval > 0 {
			m.baseCfg.SubscriptionRefresh.Interval = m.interval
		}
		if updatePolicy {
			v := test204
			m.baseCfg.SubscriptionRefresh.Test204 = &v
			m.baseCfg.SubscriptionRefresh.SiteTargets = append([]string(nil), m.siteTargets...)
		}
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.manualRefresh = make(chan struct{}, 1)
	baseCtx, startCount = m.ctx, m.status.RefreshCount
	cfg := m.baseCfg
	effectiveInterval := m.interval
	manual := m.manualRefresh
	hasWork := len(m.subscriptions) > 0 || hasManaged
	shouldRunLoop := (m.autoEnabled && effectiveInterval > 0) || hasWork
	if !m.autoEnabled || effectiveInterval <= 0 {
		m.status.Enabled = false
		m.status.NextRefresh = time.Time{}
	}
	m.mu.Unlock()

	if saveBaseCfg && cfg != nil {
		if err := cfg.SaveSettings(); err != nil {
			m.logger.Errorf("failed to save subscription config: %v", err)
		}
	}
	if !shouldRunLoop {
		m.logger.Infof("auto-refresh disabled and no sources configured, scheduler idle")
		return baseCtx, startCount
	}

	m.logger.Infof("subscription config updated: %d URLs, managed=%v, enabled=%v, interval=%s, triggerNow=%v",
		len(urls), hasManaged, enabled, effectiveInterval, triggerNow)
	m.mu.Lock()
	m.startLoopLocked()
	m.mu.Unlock()

	if triggerNow && hasWork {
		select {
		case manual <- struct{}{}:
			m.logger.Infof("triggered immediate refresh after config update")
		default:
			// A refresh is already pending
		}
	}
	return baseCtx, startCount
}

func (m *Manager) ApplyRestoredConfig(restored *config.Config) {
	if restored == nil {
		return
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.RLock()
	stopped := m.stopped
	m.mu.RUnlock()
	if stopped {
		return
	}
	m.stopLoopLocked()
	hasManaged := m.hasManagedRefreshSources()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.baseCfg = restored
	m.snapshotFromConfigLocked(restored)
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.manualRefresh = make(chan struct{}, 1)
	m.status.Enabled = false
	m.status.NextRefresh = time.Time{}
	if (m.autoEnabled && m.interval > 0) || len(m.subscriptions) > 0 || hasManaged {
		m.startLoopLocked()
	}
}

// UpdateConfigAndRefresh updates subscription config and synchronously waits for
// the first refresh to complete before returning. This ensures the caller (WebUI API)
// can confirm the update took effect.
func (m *Manager) UpdateConfigAndRefresh(urls []string, enabled bool, interval time.Duration) error {
	baseCtx, startCount := m.updateConfig(urls, enabled, interval, false, false, nil, true, true)

	if len(urls) == 0 && !m.hasManagedRefreshSources() {
		return nil
	}

	// Wait for the refresh triggered by UpdateConfig to complete
	m.mu.RLock()
	timeout := m.timeout
	healthTimeout := m.healthCheckTimeout
	m.mu.RUnlock()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := timeout + healthTimeout

	ctx, cancel := context.WithTimeout(baseCtx, deadline)
	defer cancel()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("刷新超时")
		case <-ticker.C:
			status := m.Status()
			if status.RefreshCount > startCount {
				if status.LastError != "" {
					return fmt.Errorf("刷新失败: %s", status.LastError)
				}
				return nil
			}
		}
	}
}

// RefreshNow triggers an immediate refresh.
func (m *Manager) RefreshNow() error {
	m.lifecycleMu.Lock()
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		m.lifecycleMu.Unlock()
		return context.Canceled
	}
	if m.loopDone == nil {
		m.startLoopLocked()
	}
	baseCtx, manual := m.ctx, m.manualRefresh
	timeout := m.timeout
	healthTimeout := m.healthCheckTimeout
	startCount := m.status.RefreshCount
	m.mu.Unlock()
	m.lifecycleMu.Unlock()
	select {
	case <-baseCtx.Done():
		return baseCtx.Err()
	case manual <- struct{}{}:
	default:
		// Already a refresh pending
	}

	// Wait for refresh to complete or timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	ctx, cancel := context.WithTimeout(baseCtx, timeout+healthTimeout)
	defer cancel()

	// Poll status until refresh completes
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("refresh timeout")
		case <-ticker.C:
			status := m.Status()
			if status.RefreshCount > startCount {
				if status.LastError != "" {
					return fmt.Errorf("refresh failed: %s", status.LastError)
				}
				return nil
			}
		}
	}
}

// Status returns the current refresh status.
func (m *Manager) Status() monitor.SubscriptionStatus {
	m.mu.RLock()
	status := m.status
	m.mu.RUnlock()

	// Check if nodes have been modified since last refresh
	status.NodesModified = m.CheckNodesModified()
	return status
}

// refreshLoop runs the periodic refresh.
func (m *Manager) refreshLoop(ctx context.Context, manual <-chan struct{}, interval time.Duration, autoEnabled bool) {
	var ticker *time.Ticker
	var ticks <-chan time.Time
	if autoEnabled && interval > 0 {
		ticker = time.NewTicker(interval)
		ticks = ticker.C
		defer ticker.Stop()
		// Update next refresh time only when auto-refresh is enabled
		m.mu.Lock()
		m.status.NextRefresh = time.Now().Add(interval)
		m.mu.Unlock()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			m.doRefresh(ctx)
			m.mu.Lock()
			m.status.NextRefresh = time.Now().Add(interval)
			m.mu.Unlock()
		case <-manual:
			// Always honor manual/immediate refresh regardless of enabled flag
			m.doRefresh(ctx)
			if ticker != nil {
				ticker.Reset(interval)
				m.mu.Lock()
				m.status.NextRefresh = time.Now().Add(interval)
				m.mu.Unlock()
			}
		}
	}
}

// doRefresh performs a single refresh operation.
func (m *Manager) doRefresh(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// Prevent concurrent refreshes
	if !m.refreshMu.TryLock() {
		m.logger.Warnf("refresh already in progress, skipping")
		return
	}
	defer m.refreshMu.Unlock()

	m.mu.Lock()
	m.status.IsRefreshing = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.status.IsRefreshing = false
		m.status.RefreshCount++
		m.mu.Unlock()
	}()

	m.logger.Infof("starting subscription refresh")
	if handled, err := m.refreshManagedSources(ctx); handled {
		m.mu.Lock()
		m.status.LastRefresh = time.Now()
		m.status.LastError = ""
		if err != nil {
			m.status.LastError = err.Error()
		}
		m.mu.Unlock()
		if err != nil {
			m.logger.Errorf("managed source refresh failed: %v", err)
		} else {
			m.logger.Infof("managed source refresh completed")
		}
		return
	}

	m.mu.RLock()
	hasLegacyURLs := len(m.subscriptions) > 0
	m.mu.RUnlock()
	if !hasLegacyURLs {
		m.logger.Infof("no subscriptions or refreshable sources configured, skipping tick")
		return
	}

	// Fetch nodes from all subscriptions
	nodes, err := m.fetchAllSubscriptions(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.logger.Errorf("fetch subscriptions failed: %v", err)
		m.mu.Lock()
		m.status.LastError = err.Error()
		m.status.LastRefresh = time.Now()
		m.mu.Unlock()
		return
	}

	if len(nodes) == 0 {
		m.logger.Warnf("no nodes fetched from subscriptions")
		m.mu.Lock()
		m.status.LastError = "no nodes fetched"
		m.status.LastRefresh = time.Now()
		m.mu.Unlock()
		return
	}

	m.logger.Infof("fetched %d nodes from subscriptions", len(nodes))

	// Write subscription nodes to nodes.txt
	nodesFilePath := m.getNodesFilePath()
	if err := m.writeNodesToFile(nodesFilePath, nodes); err != nil {
		m.logger.Errorf("failed to write nodes.txt: %v", err)
		m.mu.Lock()
		m.status.LastError = fmt.Sprintf("write nodes.txt: %v", err)
		m.status.LastRefresh = time.Now()
		m.mu.Unlock()
		return
	}
	m.logger.Infof("written %d nodes to %s", len(nodes), nodesFilePath)

	// Update hash and mod time after writing
	newHash := m.computeNodesHash(nodes)
	m.mu.Lock()
	m.lastSubHash = newHash
	if info, err := os.Stat(nodesFilePath); err == nil {
		m.lastNodesModTime = info.ModTime()
	} else {
		m.lastNodesModTime = time.Now()
	}
	m.status.NodesModified = false
	m.mu.Unlock()

	// Subscription refresh only updates the candidate library (nodes.txt).
	// sing-box listeners are exclusively managed by the importer pool (Promote/Demote).
	// This guarantees: WebUI port count == netstat listener count == config.yaml pool count.
	m.mu.Lock()
	m.status.LastRefresh = time.Now()
	m.status.NodeCount = len(nodes)
	m.status.LastError = ""
	m.mu.Unlock()

	m.logger.Infof("subscription refresh completed, %d candidate nodes written to nodes.txt", len(nodes))
}

func (m *Manager) refreshManagedSources(ctx context.Context) (bool, error) {
	m.mu.RLock()
	refresher := m.sourceRefresher
	test204Enabled := m.test204
	siteTargets := append([]string(nil), m.siteTargets...)
	m.mu.RUnlock()
	if refresher == nil {
		return false, nil
	}
	jobID, err := refresher.StartRefreshSourcesWithPolicy("", &test204Enabled, siteTargets)
	if errors.Is(err, importer.ErrNoRefreshSources) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		job, ok := refresher.GetRefreshJob(jobID)
		if !ok {
			return true, fmt.Errorf("managed source refresh job disappeared")
		}
		if job.Status != importer.SourceRefreshJobRunning {
			m.mu.Lock()
			m.status.NodeCount = job.Passed
			m.mu.Unlock()
			switch job.Status {
			case importer.SourceRefreshJobFinished:
				if job.Protected {
					return true, fmt.Errorf("managed source refresh protected previous pool: %s", job.ProtectionReason)
				}
				return true, nil
			case importer.SourceRefreshJobCanceled:
				return true, fmt.Errorf("managed source refresh canceled")
			default:
				if strings.TrimSpace(job.Error) != "" {
					return true, fmt.Errorf("managed source refresh failed: %s", job.Error)
				}
				return true, fmt.Errorf("managed source refresh failed")
			}
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-ticker.C:
		}
	}
}

// getNodesFilePath returns the path to nodes.txt.
func (m *Manager) getNodesFilePath() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.baseCfg.NodesFile != "" {
		return m.baseCfg.NodesFile
	}
	return filepath.Join(filepath.Dir(m.baseCfg.FilePath()), "nodes.txt")
}

// writeNodesToFile writes nodes to a file (one URI per line).
func (m *Manager) writeNodesToFile(path string, nodes []config.NodeConfig) error {
	var lines []string
	for _, node := range nodes {
		lines = append(lines, node.URI)
	}
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// computeNodesHash computes a hash of node URIs for change detection.
func (m *Manager) computeNodesHash(nodes []config.NodeConfig) string {
	var uris []string
	for _, node := range nodes {
		uris = append(uris, node.URI)
	}
	content := strings.Join(uris, "\n")
	hash := sha256.Sum256([]byte(content))
	return hex.EncodeToString(hash[:])
}

// CheckNodesModified checks if nodes.txt has been modified since last refresh.
// Uses file modification time as a fast path to avoid unnecessary file reads.
func (m *Manager) CheckNodesModified() bool {
	m.mu.RLock()
	lastHash := m.lastSubHash
	lastMod := m.lastNodesModTime
	m.mu.RUnlock()

	if lastHash == "" {
		return false // No previous refresh, can't determine modification
	}

	nodesFilePath := m.getNodesFilePath()

	// Fast path: check modification time first
	info, err := os.Stat(nodesFilePath)
	if err != nil {
		return false // File doesn't exist or can't stat
	}
	modTime := info.ModTime()
	if !modTime.After(lastMod) {
		return false // File hasn't been modified
	}

	// Slow path: file was modified, compute hash
	data, err := os.ReadFile(nodesFilePath)
	if err != nil {
		return false // File doesn't exist or can't read
	}

	// Parse nodes from file content
	var nodes []config.NodeConfig
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if config.IsProxyURI(line) {
			nodes = append(nodes, config.NodeConfig{URI: line})
		}
	}

	currentHash := m.computeNodesHash(nodes)
	changed := currentHash != lastHash

	// Update cached mod time
	m.mu.Lock()
	m.lastNodesModTime = modTime
	m.mu.Unlock()

	return changed
}

// MarkNodesModified updates the modification status.
func (m *Manager) MarkNodesModified() {
	m.mu.Lock()
	m.status.NodesModified = true
	m.mu.Unlock()
}

// fetchAllSubscriptions fetches nodes from all configured subscription URLs.
func (m *Manager) fetchAllSubscriptions(ctx context.Context) ([]config.NodeConfig, error) {
	m.mu.RLock()
	urls := append([]string(nil), m.subscriptions...)
	timeout := m.timeout
	skipTLSVerify := m.skipCertVerify
	boxMgr := m.boxMgr
	m.mu.RUnlock()
	if boxMgr != nil {
		if cfg := boxMgr.CurrentConfig(); cfg != nil {
			skipTLSVerify = cfg.SkipCertVerify
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	results := fetchSubscriptions(ctx, urls, defaultFetchConcurrency, func(fetchCtx context.Context, subURL string) ([]config.NodeConfig, error) {
		return m.fetchSubscriptionContext(fetchCtx, subURL, timeout, skipTLSVerify)
	})
	var allNodes []config.NodeConfig
	var lastErr error
	for i, result := range results {
		if result.err != nil {
			m.logger.Warnf("failed to fetch subscription %d: %v", i+1, result.err)
			lastErr = result.err
			continue
		}
		m.logger.Infof("fetched %d nodes from subscription %d", len(result.nodes), i+1)
		allNodes = append(allNodes, result.nodes...)
	}

	if len(allNodes) == 0 && lastErr != nil {
		return nil, lastErr
	}

	return allNodes, nil
}

// fetchSubscription fetches and parses a single subscription URL.
func (m *Manager) fetchSubscription(subURL string, timeout time.Duration) ([]config.NodeConfig, error) {
	m.mu.RLock()
	ctx := m.ctx
	skipTLSVerify := m.skipCertVerify
	boxMgr := m.boxMgr
	m.mu.RUnlock()
	if boxMgr != nil {
		if cfg := boxMgr.CurrentConfig(); cfg != nil {
			skipTLSVerify = cfg.SkipCertVerify
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.fetchSubscriptionContext(ctx, subURL, timeout, skipTLSVerify)
}

func fetchSubscriptions(ctx context.Context, urls []string, limit int, fetch func(context.Context, string) ([]config.NodeConfig, error)) []subscriptionFetchResult {
	results := make([]subscriptionFetchResult, len(urls))
	if len(urls) == 0 || fetch == nil {
		return results
	}
	if limit <= 0 || limit > len(urls) {
		limit = len(urls)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for worker := 0; worker < limit; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					results[index].err = ctx.Err()
					continue
				}
				results[index].nodes, results[index].err = fetch(ctx, urls[index])
			}
		}()
	}
	for index := range urls {
		select {
		case jobs <- index:
		case <-ctx.Done():
			results[index].err = ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	return results
}

func (m *Manager) fetchSubscriptionContext(ctx context.Context, subURL string, timeout time.Duration, skipTLSVerify bool) ([]config.NodeConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := subfetch.Fetch(ctx, subURL, subfetch.Options{
		Timeout:       timeout,
		SkipTLSVerify: skipTLSVerify,
		ProxyFallback: func(ctx context.Context, rawURL string, headers http.Header) ([]byte, error) {
			return m.fetchSubscriptionViaPool(ctx, rawURL, headers, timeout, skipTLSVerify)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	return config.ParseSubscriptionContent(string(body))
}

func (m *Manager) fetchSubscriptionViaPool(ctx context.Context, rawURL string, headers http.Header, timeout time.Duration, skipTLSVerify bool) ([]byte, error) {
	if m.boxMgr == nil {
		return nil, fmt.Errorf("box manager unavailable")
	}
	nodes, err := m.boxMgr.ListConfigNodes(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("当前没有池内节点可用于拉取订阅")
	}
	var errs []string
	for _, node := range nodes {
		if strings.TrimSpace(node.URI) == "" {
			continue
		}
		client, closeClient, clientErr := importer.NewHTTPClientForURI(ctx, builder.BuildSingleNodeOutbound, node.Name, node.URI, timeout, skipTLSVerify)
		if clientErr != nil {
			errs = append(errs, node.Name+": "+clientErr.Error())
			continue
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if reqErr != nil {
			closeClient()
			return nil, reqErr
		}
		req.Header = headers.Clone()
		resp, doErr := client.Do(req)
		if doErr != nil {
			closeClient()
			errs = append(errs, node.Name+": "+doErr.Error())
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			closeClient()
			errs = append(errs, node.Name+": HTTP "+resp.Status)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		closeClient()
		if readErr != nil {
			errs = append(errs, node.Name+": "+readErr.Error())
			continue
		}
		return body, nil
	}
	if len(errs) == 0 {
		return nil, fmt.Errorf("没有可用于拉取订阅的池内节点")
	}
	return nil, fmt.Errorf("%s", strings.Join(errs, " | "))
}

type defaultLogger struct{}

func (defaultLogger) Infof(format string, args ...any) {
	log.Printf("[subscription] "+format, args...)
}

func (defaultLogger) Warnf(format string, args ...any) {
	log.Printf("[subscription] WARN: "+format, args...)
}

func (defaultLogger) Errorf(format string, args ...any) {
	log.Printf("[subscription] ERROR: "+format, args...)
}
