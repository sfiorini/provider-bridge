package dbsqlite_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"providerbridge/internal/config"
	dbsqlite "providerbridge/internal/extension/db/sqlite"
	"providerbridge/internal/extension/plugin"
)

func TestName(t *testing.T) {
	p := dbsqlite.NewPlugin()
	if p.Name() != "db_sqlite" {
		t.Fatalf("Name() = %q, want %q", p.Name(), "db_sqlite")
	}
}

func TestDBProviderNilWhenDisabled(t *testing.T) {
	p := dbsqlite.NewPlugin()
	if p.DBProvider() != nil {
		t.Fatal("DBProvider() should be nil before Init")
	}
}

func TestDBProviderNilWhenPathEmpty(t *testing.T) {
	p := dbsqlite.NewPlugin()
	cfg := &dbsqlite.Config{Path: ""}
	ctx := plugin.PluginContext{
		Config:    cfg,
		AppConfig: config.Config{},
	}
	if err := p.Init(ctx); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	if p.DBProvider() != nil {
		t.Fatal("DBProvider() should be nil when path is empty")
	}
}

func TestOpenAndClose(t *testing.T) {
	p := dbsqlite.NewPlugin()
	wal := false
	cfg := &dbsqlite.Config{
		Path: t.TempDir() + "/test.db",
		WAL:  &wal,
	}
	ctx := plugin.PluginContext{Config: cfg, AppConfig: config.Config{}}
	if err := p.Init(ctx); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	prov := p.DBProvider()
	if prov == nil {
		t.Fatal("DBProvider() should not be nil")
	}

	if err := prov.Open(context.Background()); err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer prov.Close()

	if err := prov.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}

	if prov.Dialect() != "sqlite" {
		t.Fatalf("Dialect() = %q, want %q", prov.Dialect(), "sqlite")
	}

	feat := prov.Features()
	if !feat.SupportsPragma {
		t.Fatal("Features().SupportsPragma should be true")
	}
	if feat.WorkerBound {
		t.Fatal("Features().WorkerBound should be false")
	}
}

func TestOpenCreatesParentDirectories(t *testing.T) {
	p := dbsqlite.NewPlugin()
	wal := false
	dir := filepath.Join(t.TempDir(), "nested", "data")
	dbPath := filepath.Join(dir, "provider-bridge.db")
	cfg := &dbsqlite.Config{
		Path: dbPath,
		WAL:  &wal,
	}
	ctx := plugin.PluginContext{Config: cfg, AppConfig: config.Config{}}
	if err := p.Init(ctx); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	prov := p.DBProvider()
	if prov == nil {
		t.Fatal("DBProvider() should not be nil")
	}

	if err := prov.Open(context.Background()); err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer prov.Close()

	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("stat db path after Open(): %v", err)
	}
}

func TestConfigSpecs(t *testing.T) {
	specs := dbsqlite.ConfigSpecs()
	if len(specs) != 1 {
		t.Fatalf("ConfigSpecs returned %d specs, want 1", len(specs))
	}
	if specs[0].Name != "db_sqlite" {
		t.Fatalf("spec.Name = %q, want %q", specs[0].Name, "db_sqlite")
	}
}

func TestInterfaceCompliance(t *testing.T) {
	p := dbsqlite.NewPlugin()
	var _ plugin.Plugin = p
	var _ plugin.ConfigSpecProvider = p
	var _ plugin.DBProvider = p
}

func TestConnectionPoolEnforcesForeignKeys(t *testing.T) {
	p := dbsqlite.NewPlugin()
	cfg := &dbsqlite.Config{Path: filepath.Join(t.TempDir(), "bridge.db"), MaxOpenConns: 2}
	if err := p.Init(plugin.PluginContext{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	provider := p.DBProvider()
	ctx := context.Background()
	if err := provider.Open(ctx); err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	for i := 0; i < 2; i++ {
		conn, err := provider.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var enabled int
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
			t.Fatalf("connection %d: foreign_keys=%d err=%v", i, enabled, err)
		}
	}
}
