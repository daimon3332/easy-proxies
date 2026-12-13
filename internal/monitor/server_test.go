package monitor

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"easy_proxies/internal/config"
)

func TestUpdateSettingsRejectsUnsupportedProbeTarget(t *testing.T) {
	s := &Server{}
	err := s.updateSettings("", "https://example.com/generate_204", false, nil, false)
	if err == nil {
		t.Fatal("expected unsupported probe target error")
	}
	if !strings.Contains(err.Error(), "探测目标只支持") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestHandleFavicon(t *testing.T) {
	recorder := httptest.NewRecorder()
	(&Server{}).handleFavicon(recorder, httptest.NewRequest(http.MethodGet, "/favicon.svg", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "image/svg+xml" {
		t.Fatalf("unexpected content type: %q", contentType)
	}
	if cacheControl := recorder.Header().Get("Cache-Control"); cacheControl != "public, max-age=86400" {
		t.Fatalf("unexpected cache control: %q", cacheControl)
	}
	if body := recorder.Body.String(); !strings.Contains(body, "<svg") || !strings.Contains(body, "Easy Proxies") {
		t.Fatalf("unexpected favicon body: %q", body)
	}
}

func webUISource(t *testing.T) string {
	t.Helper()
	var source strings.Builder
	err := fs.WalkDir(embeddedFS, "assets", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		switch path.Ext(name) {
		case ".html", ".js", ".css":
			data, err := embeddedFS.ReadFile(name)
			if err != nil {
				return err
			}
			source.Write(data)
			source.WriteByte('\n')
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return source.String()
}

func TestHandleIndexServesShellAndAssets(t *testing.T) {
	recorder := httptest.NewRecorder()
	server := &Server{}
	server.handleIndex(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", recorder.Code)
	}
	for _, ref := range regexp.MustCompile(`(?:src|href)="(/assets/[^"]+)"`).FindAllStringSubmatch(recorder.Body.String(), -1) {
		asset := httptest.NewRecorder()
		server.handleAsset(asset, httptest.NewRequest(http.MethodGet, ref[1], nil))
		if asset.Code != http.StatusOK || asset.Body.Len() == 0 {
			t.Fatalf("asset %s status=%d", ref[1], asset.Code)
		}
		if asset.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("asset %s cache control = %q", ref[1], asset.Header().Get("Cache-Control"))
		}
	}
	for _, bad := range []string{"/assets/../server.go", "/assets/js/", "/assets/missing.js", "/assets/index.html"} {
		asset := httptest.NewRecorder()
		server.handleAsset(asset, httptest.NewRequest(http.MethodGet, bad, nil))
		if asset.Code != http.StatusNotFound {
			t.Fatalf("asset %s status=%d, want 404", bad, asset.Code)
		}
	}
	body := webUISource(t)
	for _, marker := range []string{"easy_proxies_active_refresh_job", "failed_nodes", "refresh-modal", "probe_round_done", "重新检测部分完成", "正在应用节点和端口", "正在验证端口监听", "恢复检测前节点池", "测速已终止，检测前节点池已恢复", "return await retestNodes([id])", "dialog.dataset.refreshShell", "const scrollTop=listHost.scrollTop", "listHost.scrollTop=scrollTop"} {
		if !strings.Contains(body, marker) {
			t.Fatalf("index is missing refresh UI marker %q", marker)
		}
	}
}

func TestWebUIKeepsDecisionDataAndRemovesRedundantCopy(t *testing.T) {
	page := webUISource(t)
	for _, required := range []string{
		`id="pageTitle" class="sr-only"`,
		`所选项目必须全部成功`,
		`export-tag-row`,
		`备份文件夹`,
		`默认 /easy_proxies`,
	} {
		if !strings.Contains(page, required) {
			t.Fatalf("WebUI missing required decision data %q", required)
		}
	}
	for _, removed := range []string{
		`粘贴订阅 URL，自动测速并生成本地端口`,
		`按 Tag 导出原始来源类型；多个 Tag 会自动打包为 ZIP。`,
		`完整保存设置、订阅、导入节点和节点池状态。`,
		`备份文件保存在当前设备；恢复前会校验文件，运行中的任务结束后才能恢复。`,
		`地址、账号和密码明文显示并保存，远程文件只写入指定目录。`,
		`默认检测 Google 204，失败时使用 Cloudflare 204 兜底。`,
		`只处理当前页面的节点；节点池/候选失败会进入失败节点，失败节点成功后按上方开关处理。`,
	} {
		if strings.Contains(page, removed) {
			t.Fatalf("WebUI still contains redundant copy %q", removed)
		}
	}
}

func TestWebUIKeepsImportChainSelectionAndExposesTagBindingActions(t *testing.T) {
	page := webUISource(t)
	for _, required := range []string{
		`IMPORT_CHAIN_PROFILE_KEY`,
		`S.chainProfileID=qs('#importChain')?.value||''`,
		`openTagBindingDialog`,
		`设置所选前置代理`,
		`设置全部前置代理`,
		`/api/import/bindings`,
	} {
		if !strings.Contains(page, required) {
			t.Fatalf("WebUI missing Tag binding marker %q", required)
		}
	}
}

type fakeSubscriptionScheduleRefresher struct {
	status      SubscriptionStatus
	calls       int
	urls        []string
	enabled     bool
	interval    time.Duration
	test204     bool
	siteTargets []string
	triggerNow  bool
}

func (f *fakeSubscriptionScheduleRefresher) RefreshNow() error          { return nil }
func (f *fakeSubscriptionScheduleRefresher) Status() SubscriptionStatus { return f.status }
func (f *fakeSubscriptionScheduleRefresher) UpdateConfig([]string, bool, time.Duration) {
}
func (f *fakeSubscriptionScheduleRefresher) UpdateConfigAndRefresh([]string, bool, time.Duration) error {
	return nil
}
func (f *fakeSubscriptionScheduleRefresher) ApplyScheduleConfig(urls []string, enabled bool, interval time.Duration, test204 bool, siteTargets []string, triggerNow bool) {
	f.calls++
	f.urls = append([]string(nil), urls...)
	f.enabled = enabled
	f.interval = interval
	f.test204 = test204
	f.siteTargets = append([]string(nil), siteTargets...)
	f.triggerNow = triggerNow
	f.status.Enabled = enabled
}

func TestHandleSubscriptionConfigUpdatesSchedulerWhenRefreshFalse(t *testing.T) {
	cfg := &config.Config{}
	cfg.SetFilePath(filepath.Join(t.TempDir(), "config.yaml"))
	if err := cfg.SaveFull(); err != nil {
		t.Fatal(err)
	}
	refresher := &fakeSubscriptionScheduleRefresher{}
	server := &Server{cfgSrc: cfg, subRefresher: refresher}

	body := `{"subscriptions":["https://example.test/sub"],"enabled":true,"interval":"1h","refresh":false,"test_204":false,"site_targets":["google"]}`
	rec := httptest.NewRecorder()
	server.handleSubscriptionConfig(rec, httptest.NewRequest(http.MethodPut, "/api/subscription/config", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if refresher.calls != 1 || !refresher.enabled || refresher.interval != time.Hour || refresher.test204 || refresher.triggerNow || len(refresher.siteTargets) != 1 || refresher.siteTargets[0] != "google" {
		t.Fatalf("scheduler update = %#v", refresher)
	}

	// Reject interval shorter than 5 minutes explicitly.
	bad := httptest.NewRecorder()
	server.handleSubscriptionConfig(bad, httptest.NewRequest(http.MethodPut, "/api/subscription/config", strings.NewReader(`{"enabled":true,"interval":"1m","refresh":false}`)))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("short interval status=%d, want 400", bad.Code)
	}

	// Status endpoint must report scheduler's real enabled flag.
	refresher.status.Enabled = false
	statusRec := httptest.NewRecorder()
	server.handleSubscriptionStatus(statusRec, httptest.NewRequest(http.MethodGet, "/api/subscription/status", nil))
	if statusRec.Code != http.StatusOK || !strings.Contains(statusRec.Body.String(), `"enabled":false`) {
		t.Fatalf("status=%d body=%s, want enabled:false", statusRec.Code, statusRec.Body.String())
	}
}

type fakeSettingsRuntimeNodeMgr struct {
	NodeManager
	runtimeCfg *config.Config
	pendingCfg *config.Config
}

func (f *fakeSettingsRuntimeNodeMgr) RuntimeConfig() *config.Config {
	if f.runtimeCfg == nil {
		return nil
	}
	copied := *f.runtimeCfg
	return &copied
}

func (f *fakeSettingsRuntimeNodeMgr) TriggerReload(context.Context) error {
	if f.pendingCfg != nil {
		copied := *f.pendingCfg
		f.runtimeCfg = &copied
	}
	return nil
}

type fakeRuntimeSyncImportSvc struct {
	ImportService
	syncedModes   []string
	deleteSubErr  error
	syncPortsCall int
}

func (f *fakeRuntimeSyncImportSvc) UpdateRuntimeConfig(cfg *config.Config) {
	if cfg != nil {
		f.syncedModes = append(f.syncedModes, cfg.Mode)
	}
}

func (f *fakeRuntimeSyncImportSvc) SyncRuntimePorts(context.Context) error {
	f.syncPortsCall++
	return nil
}

func (f *fakeRuntimeSyncImportSvc) DeleteBySubscription(string) (int, error) {
	return 0, f.deleteSubErr
}

func TestSettingsConsecutivePendingModeDoesNotSwitchTesterBeforeReload(t *testing.T) {
	cfg := &config.Config{
		Mode:      "multi-port",
		MultiPort: config.MultiPortConfig{Address: "127.0.0.1", BasePort: 24000},
		Listener:  config.ListenerConfig{Address: "127.0.0.1", Port: 2323},
	}
	cfg.SetFilePath(filepath.Join(t.TempDir(), "config.yaml"))
	if err := cfg.SaveFull(); err != nil {
		t.Fatal(err)
	}
	runtimeCopy := *cfg
	nodeMgr := &fakeSettingsRuntimeNodeMgr{runtimeCfg: &runtimeCopy, pendingCfg: cfg}
	importSvc := &fakeRuntimeSyncImportSvc{}
	server := &Server{cfgSrc: cfg, nodeMgr: nodeMgr, importSvc: importSvc}

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		server.handleSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"mode":"pool"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT #%d status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
		if len(importSvc.syncedModes) == 0 || importSvc.syncedModes[len(importSvc.syncedModes)-1] != "multi-port" {
			t.Fatalf("PUT #%d prematurely synced tester mode before reload: %v", i+1, importSvc.syncedModes)
		}
	}

	reloadRec := httptest.NewRecorder()
	server.handleReload(reloadRec, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
	if reloadRec.Code != http.StatusOK {
		t.Fatalf("POST /api/reload status=%d body=%s", reloadRec.Code, reloadRec.Body.String())
	}
	if importSvc.syncedModes[len(importSvc.syncedModes)-1] != "pool" {
		t.Fatalf("tester mode after reload = %v, want pool", importSvc.syncedModes)
	}
}

func TestSubscriptionDeleteSyncsSchedulerWhenNodeDeleteFails(t *testing.T) {
	cfg := &config.Config{
		Subscriptions: []string{"https://example.test/a", "https://example.test/b"},
		SubscriptionRefresh: config.SubscriptionRefreshConfig{
			Enabled:  true,
			Interval: time.Hour,
		},
	}
	cfg.SetFilePath(filepath.Join(t.TempDir(), "config.yaml"))
	if err := cfg.SaveFull(); err != nil {
		t.Fatal(err)
	}
	refresher := &fakeSubscriptionScheduleRefresher{}
	importSvc := &fakeRuntimeSyncImportSvc{deleteSubErr: errors.New("reload failed")}
	server := &Server{cfgSrc: cfg, subRefresher: refresher, importSvc: importSvc}

	rec := httptest.NewRecorder()
	server.handleSubscriptionDelete(rec, httptest.NewRequest(http.MethodPost, "/api/subscription/delete", strings.NewReader(`{"url":"https://example.test/a"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d, want 500", rec.Code)
	}
	if refresher.calls != 1 || refresher.triggerNow || len(refresher.urls) != 1 || refresher.urls[0] != "https://example.test/b" {
		t.Fatalf("scheduler after failed node delete = %#v, want 1 call with remaining URL and triggerNow=false", refresher)
	}
}

func TestSettingsEmptyPoolStartupDoesNotSwitchTesterBeforeReload(t *testing.T) {
	cfg := &config.Config{
		Mode:      "multi-port",
		MultiPort: config.MultiPortConfig{Address: "127.0.0.1", BasePort: 24000},
		Listener:  config.ListenerConfig{Address: "127.0.0.1", Port: 2323},
	}
	cfg.SetFilePath(filepath.Join(t.TempDir(), "config.yaml"))
	if err := cfg.SaveFull(); err != nil {
		t.Fatal(err)
	}
	// Empty-pool startup: runtimeCfg is nil because sing-box has not started yet.
	nodeMgr := &fakeSettingsRuntimeNodeMgr{runtimeCfg: nil, pendingCfg: cfg}
	importSvc := &fakeRuntimeSyncImportSvc{}
	server := &Server{cfgSrc: cfg, nodeMgr: nodeMgr, importSvc: importSvc}

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		server.handleSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"mode":"pool"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT #%d status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
		if len(importSvc.syncedModes) != 0 {
			t.Fatalf("PUT #%d prematurely synced tester during empty-pool startup: %v", i+1, importSvc.syncedModes)
		}
	}

	reloadRec := httptest.NewRecorder()
	server.handleReload(reloadRec, httptest.NewRequest(http.MethodPost, "/api/reload", nil))
	if reloadRec.Code != http.StatusOK {
		t.Fatalf("POST /api/reload status=%d body=%s", reloadRec.Code, reloadRec.Body.String())
	}
	if len(importSvc.syncedModes) == 0 || importSvc.syncedModes[len(importSvc.syncedModes)-1] != "pool" {
		t.Fatalf("tester mode after reload = %v, want pool", importSvc.syncedModes)
	}
}
