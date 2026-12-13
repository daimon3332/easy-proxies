package app

import (
	"path/filepath"
	"testing"

	"easy_proxies/internal/config"
	"easy_proxies/internal/importer"
)

func TestSyncPoolRuntimePortsPersistsRebuiltAssignments(t *testing.T) {
	store, err := importer.NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pool := []importer.ManagedNode{{
		ID: "node", Name: "old", URI: "socks5://127.0.0.1:1", Port: 24000,
		State: importer.StateInPool, InPool: true,
	}}
	if err := store.UpsertNodes(pool); err != nil {
		t.Fatal(err)
	}
	configured := []config.NodeConfig{{Name: "runtime", URI: pool[0].URI, Port: 24005}}
	if err := syncPoolRuntimePorts(store, pool, configured, true); err != nil {
		t.Fatal(err)
	}
	updated, ok := store.GetNode("node")
	if !ok || updated.Port != 24005 || updated.Name != "runtime" {
		t.Fatalf("updated node = %#v, found = %v", updated, ok)
	}
}

func TestSyncPoolRuntimePortsAllowsZeroPortInPoolMode(t *testing.T) {
	store, err := importer.NewStore(filepath.Join(t.TempDir(), "managed_nodes.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pool := []importer.ManagedNode{{
		ID: "node", Name: "old", URI: "socks5://127.0.0.1:1", Port: 24000,
		State: importer.StateInPool, InPool: true,
	}}
	if err := store.UpsertNodes(pool); err != nil {
		t.Fatal(err)
	}
	configured := []config.NodeConfig{{Name: "runtime", URI: pool[0].URI, Port: 0}}
	if err := syncPoolRuntimePorts(store, pool, configured, false); err != nil {
		t.Fatalf("syncPoolRuntimePorts(pool) error = %v", err)
	}
	updated, ok := store.GetNode("node")
	if !ok || updated.Port != 0 || updated.Name != "runtime" {
		t.Fatalf("updated node = %#v, found = %v", updated, ok)
	}
	if err := syncPoolRuntimePorts(store, pool, configured, true); err == nil {
		t.Fatal("syncPoolRuntimePorts(multi-port) accepted Port=0")
	}
	// Duplicate routes must be rejected instead of silently taking the last port.
	dup := []config.NodeConfig{
		{Name: "a", URI: pool[0].URI, Port: 24000},
		{Name: "b", URI: pool[0].URI, Port: 24001},
	}
	if err := syncPoolRuntimePorts(store, pool, dup, true); err == nil {
		t.Fatal("syncPoolRuntimePorts() accepted duplicate route entries")
	}
}
