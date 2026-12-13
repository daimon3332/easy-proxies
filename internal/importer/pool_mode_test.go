package importer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"easy_proxies/internal/config"
)

type poolModeNodeManagerStub struct {
	cfg       *config.Config
	nodes     []config.NodeConfig
	reloadErr error
	deleteErr error
}

func (m *poolModeNodeManagerStub) CurrentConfig() *config.Config {
	return m.cfg
}

func (m *poolModeNodeManagerStub) ListConfigNodes(context.Context) ([]config.NodeConfig, error) {
	out := make([]config.NodeConfig, len(m.nodes))
	copy(out, m.nodes)
	return out, nil
}

func (m *poolModeNodeManagerStub) CreateNode(_ context.Context, node config.NodeConfig) (config.NodeConfig, error) {
	if m.cfg != nil && m.cfg.RequiresNodePorts() && node.Port == 0 {
		node.Port = uint16(24000 + len(m.nodes))
	}
	m.nodes = append(m.nodes, node)
	return node, nil
}

func (m *poolModeNodeManagerStub) CreateNodes(ctx context.Context, nodes []config.NodeConfig) ([]config.NodeConfig, error) {
	created := make([]config.NodeConfig, 0, len(nodes))
	for _, node := range nodes {
		item, err := m.CreateNode(ctx, node)
		if err != nil {
			return nil, err
		}
		created = append(created, item)
	}
	return created, nil
}

func (m *poolModeNodeManagerStub) DeleteNodes(_ context.Context, names []string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	drop := make(map[string]struct{}, len(names))
	for _, name := range names {
		drop[name] = struct{}{}
	}
	kept := make([]config.NodeConfig, 0, len(m.nodes))
	for _, node := range m.nodes {
		if _, ok := drop[node.Name]; !ok {
			kept = append(kept, node)
		}
	}
	m.nodes = kept
	return nil
}

func (m *poolModeNodeManagerStub) RestoreConfigNodes(_ context.Context, nodes []config.NodeConfig) error {
	m.nodes = append([]config.NodeConfig(nil), nodes...)
	return nil
}

func (m *poolModeNodeManagerStub) TriggerReload(context.Context) error { return m.reloadErr }

func (m *poolModeNodeManagerStub) VerifyRuntime(context.Context) error { return nil }

func TestVerifyAppliedRuntimeAllowsZeroPortInPoolModeOnly(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	node := ManagedNode{
		ID:     "n1",
		Name:   "pool-1",
		URI:    "socks5://127.0.0.1:1080",
		Port:   24000,
		State:  StateInPool,
		InPool: true,
	}
	if err := store.UpsertNode(node); err != nil {
		t.Fatal(err)
	}

	mgr := &poolModeNodeManagerStub{
		cfg:   &config.Config{Mode: "pool", Listener: config.ListenerConfig{Address: "127.0.0.1", Port: 2323}},
		nodes: []config.NodeConfig{{Name: "pool-1", URI: node.URI, Port: 0}},
	}
	svc := NewService(store, NewNodeTester(nil), mgr)

	if err := svc.verifyAppliedRuntime(context.Background()); err != nil {
		t.Fatalf("verifyAppliedRuntime(pool) error = %v", err)
	}
	updated, ok := store.GetNode("n1")
	if !ok || updated.Port != 0 {
		t.Fatalf("stored pool node port = %d, want 0", updated.Port)
	}

	mgr.cfg = &config.Config{Mode: "multi-port"}
	if err := svc.verifyAppliedRuntime(context.Background()); err == nil {
		t.Fatal("verifyAppliedRuntime(multi-port) accepted Port=0")
	}
}

func TestNodeTesterUpdateRuntimeConfigClearsProxyInPoolMode(t *testing.T) {
	tester := NewNodeTester(nil, WithRuntimeProxy("127.0.0.1", "u", "p"))
	node := ManagedNode{ID: "n1", URI: "socks5://127.0.0.1:1080", State: StateInPool, InPool: true, Port: 0}

	// In multi-port mode, missing runtime port must be rejected.
	if res := tester.probeRuntimeListener(context.Background(), node, DefaultProbeTarget, DefaultProbeTimeout, TestResult{LatencyMs: 12}); res.Error == nil {
		t.Fatal("probeRuntimeListener() unexpectedly succeeded with multi-port runtime proxy and Port=0")
	}

	// Hot-switching to pool mode disables per-node runtime listener checks.
	tester.UpdateRuntimeConfig(&config.Config{
		Mode:       "pool",
		Management: config.ManagementConfig{ProbeTarget: AlternateProbeTarget},
	})
	res := tester.probeRuntimeListener(context.Background(), node, AlternateProbeTarget, DefaultProbeTimeout, TestResult{LatencyMs: 12})
	if res.Error != nil || res.LatencyMs != 12 {
		t.Fatalf("probeRuntimeListener(pool) = %#v, want pass-through latency=12", res)
	}
	if got := tester.currentProbeTarget(); got != AlternateProbeTarget {
		t.Fatalf("probeTarget = %q, want %q", got, AlternateProbeTarget)
	}
}

func TestApplyConnectivityPoolSucceedsInPoolModeWithZeroNodePorts(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	node := ManagedNode{
		ID:        "n1",
		Name:      "dxf-1",
		TagPrefix: "dxf",
		URI:       "socks5://127.0.0.1:1080",
		State:     StatePassed,
		Enabled:   true,
	}
	if err := store.UpsertNode(node); err != nil {
		t.Fatal(err)
	}
	mgr := &poolModeNodeManagerStub{
		cfg: &config.Config{Mode: "pool", Listener: config.ListenerConfig{Address: "127.0.0.1", Port: 2323}},
	}
	svc := NewService(store, NewNodeTester(nil), mgr)

	fingerprint := connectivityRouteFingerprint(node)
	svc.connectivityJobs["job-pool"] = &connectivityJobState{
		job:                ConnectivityJob{ID: "job-pool", Status: ConnectivityJobFinished, Tags: []string{"dxf"}, Targets: []string{"google"}},
		chainProfilesToken: svc.connectivityChainProfilesToken(),
		routes:             map[string]connectivityRoute{fingerprint: {node: node, tags: []string{"dxf"}, fingerprint: fingerprint}},
		results: map[string]ConnectivityResult{connectivityResultKey(node.ID, "google"): {
			NodeID:           node.ID,
			NodeName:         node.Name,
			RouteFingerprint: fingerprint,
			Tags:             []string{"dxf"},
			TargetID:         "google",
			Success:          true,
			Verdict:          ConnectivityVerdictUsable,
		}},
	}

	req := ConnectivityPortRequest{JobID: "job-pool", Tags: []string{"dxf"}, Targets: []string{"google"}}
	preview, err := svc.PreviewConnectivityPool(req)
	if err != nil {
		t.Fatalf("PreviewConnectivityPool() error = %v", err)
	}
	req.PreviewToken = preview.PreviewToken
	applied, err := svc.ApplyConnectivityPool(context.Background(), req)
	if err != nil {
		t.Fatalf("ApplyConnectivityPool(pool) error = %v", err)
	}
	if applied.PoolCount != 1 {
		t.Fatalf("PoolCount = %d, want 1", applied.PoolCount)
	}
	stored, ok := store.GetNode(node.ID)
	if !ok || !stored.InPool || stored.Port != 0 {
		t.Fatalf("stored node = %#v, found=%v", stored, ok)
	}
}

func TestPromoteAndDeletePropagateTriggerReloadError(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	passed := ManagedNode{ID: "p1", Name: "pass-1", URI: "socks5://127.0.0.1:1080", State: StatePassed, Enabled: true}
	pooled := ManagedNode{ID: "i1", Name: "pool-1", URI: "socks5://127.0.0.1:1081", State: StateInPool, InPool: true, Port: 24000, Enabled: true}
	if err := store.UpsertNodes([]ManagedNode{passed, pooled}); err != nil {
		t.Fatal(err)
	}
	mgr := &poolModeNodeManagerStub{
		cfg:       &config.Config{Mode: "multi-port"},
		nodes:     []config.NodeConfig{{Name: pooled.Name, URI: pooled.URI, Port: 24000}},
		reloadErr: errors.New("bind failed"),
	}
	svc := NewService(store, NewNodeTester(nil), mgr)

	if _, err := svc.Promote(passed.ID, true); err == nil {
		t.Fatal("Promote() swallowed TriggerReload error")
	}
	// Reload failure must roll back InPool/State so retrying Promote succeeds once reload recovers.
	rolledBack, ok := store.GetNode(passed.ID)
	if !ok || rolledBack.InPool || rolledBack.State != StatePassed {
		t.Fatalf("Promote() did not roll back node after reload failure: %#v", rolledBack)
	}
	if _, err := svc.PromoteMany([]string{passed.ID}, true); err == nil {
		t.Fatal("PromoteMany() swallowed TriggerReload error")
	}
	rolledBackMany, ok := store.GetNode(passed.ID)
	if !ok || rolledBackMany.InPool || rolledBackMany.State != StatePassed {
		t.Fatalf("PromoteMany() did not roll back node after reload failure: %#v", rolledBackMany)
	}
	mgr.reloadErr = nil
	if promoted, err := svc.Promote(passed.ID, true); err != nil || !promoted.InPool {
		t.Fatalf("Promote() retry after rollback failed: node=%#v err=%v", promoted, err)
	}

	mgr.reloadErr = errors.New("bind failed")
	if err := svc.Delete(pooled.ID); err == nil {
		t.Fatal("Delete() swallowed TriggerReload error")
	}
	if _, err := svc.DeleteMany([]string{pooled.ID}); err == nil {
		t.Fatal("DeleteMany() swallowed TriggerReload error")
	}
}

func TestSyncPoolRuntimePortsDoesNotResurrectDeletedNodes(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	kept := ManagedNode{ID: "kept", Name: "old-name", URI: "socks5://127.0.0.1:1080", LatencyMs: 42, State: StateInPool, InPool: true, Port: 24000}
	deleted := ManagedNode{ID: "deleted", Name: "gone", URI: "socks5://127.0.0.1:1081", State: StateInPool, InPool: true, Port: 24001}
	if err := store.UpsertNodes([]ManagedNode{kept, deleted}); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteNode(deleted.ID); err != nil {
		t.Fatal(err)
	}
	err = store.SyncPoolRuntimePorts(map[string]config.NodeConfig{
		kept.URI + "\x00":    {Name: "new-name", URI: kept.URI, Port: 24010},
		deleted.URI + "\x00": {Name: "gone", URI: deleted.URI, Port: 24011},
	})
	if err != nil {
		t.Fatalf("SyncPoolRuntimePorts() error = %v", err)
	}
	if _, exists := store.GetNode(deleted.ID); exists {
		t.Fatal("SyncPoolRuntimePorts() resurrected a deleted node")
	}
	updated, ok := store.GetNode(kept.ID)
	if !ok || updated.Port != 24010 || updated.Name != "new-name" || updated.LatencyMs != 42 {
		t.Fatalf("updated node = %#v, want port=24010 name=new-name latency=42", updated)
	}
}

func TestPromoteRollbackSurfacesConfigRollbackFailure(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	passed := ManagedNode{ID: "p1", Name: "pass-1", URI: "socks5://127.0.0.1:1080", State: StatePassed, Enabled: true}
	passed2 := ManagedNode{ID: "p2", Name: "pass-2", URI: "socks5://127.0.0.1:1082", State: StatePassed, Enabled: true}
	if err := store.UpsertNodes([]ManagedNode{passed, passed2}); err != nil {
		t.Fatal(err)
	}
	mgr := &poolModeNodeManagerStub{
		cfg:       &config.Config{Mode: "multi-port"},
		reloadErr: errors.New("bind failed"),
		deleteErr: errors.New("disk read-only"),
	}
	svc := NewService(store, NewNodeTester(nil), mgr)

	_, err = svc.Promote(passed.ID, true)
	if err == nil {
		t.Fatal("Promote() expected error")
	}
	if strings.Contains(err.Error(), "已恢复节点状态") {
		t.Fatalf("Promote() claimed full rollback despite config rollback failure: %v", err)
	}
	if !strings.Contains(err.Error(), "disk read-only") {
		t.Fatalf("Promote() dropped rollback error: %v", err)
	}

	_, err = svc.PromoteMany([]string{passed2.ID}, true)
	if err == nil {
		t.Fatal("PromoteMany() expected error")
	}
	if strings.Contains(err.Error(), "已恢复节点状态") {
		t.Fatalf("PromoteMany() claimed full rollback despite config rollback failure: %v", err)
	}
	if !strings.Contains(err.Error(), "disk read-only") {
		t.Fatalf("PromoteMany() dropped rollback error: %v", err)
	}
}

func TestVerifyAppliedRuntimeDoesNotClobberOtherFields(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	node := ManagedNode{
		ID:        "n1",
		Name:      "old-name",
		URI:       "socks5://127.0.0.1:1080",
		Port:      24000,
		LatencyMs: 88,
		State:     StateInPool,
		InPool:    true,
	}
	if err := store.UpsertNode(node); err != nil {
		t.Fatal(err)
	}
	mgr := &poolModeNodeManagerStub{
		cfg:   &config.Config{Mode: "multi-port"},
		nodes: []config.NodeConfig{{Name: "new-name", URI: node.URI, Port: 24020}},
	}
	svc := NewService(store, NewNodeTester(nil), mgr)
	if err := svc.verifyAppliedRuntime(context.Background()); err != nil {
		t.Fatalf("verifyAppliedRuntime() error = %v", err)
	}
	got, ok := store.GetNode(node.ID)
	if !ok || got.Port != 24020 || got.Name != "new-name" || got.LatencyMs != 88 {
		t.Fatalf("node after verifyAppliedRuntime = %#v, want port=24020 name=new-name latency=88", got)
	}
}

func TestRollbackPromotedConfigMatchesRouteIdentity(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Pre-existing restored node shares name "node-a" but has a different URI.
	mgr := &poolModeNodeManagerStub{
		cfg:   &config.Config{Mode: "multi-port"},
		nodes: []config.NodeConfig{{Name: "node-a", URI: "socks5://127.0.0.1:1080", Port: 24000}},
	}
	svc := NewService(store, NewNodeTester(nil), mgr)
	if err := svc.rollbackPromotedConfig(context.Background(), []config.NodeConfig{
		{Name: "node-a", URI: "socks5://127.0.0.1:1099"},
	}); err != nil {
		t.Fatalf("rollbackPromotedConfig() error = %v", err)
	}
	if len(mgr.nodes) != 1 || mgr.nodes[0].URI != "socks5://127.0.0.1:1080" {
		t.Fatalf("rollbackPromotedConfig() deleted pre-existing node with different route: %#v", mgr.nodes)
	}
}
