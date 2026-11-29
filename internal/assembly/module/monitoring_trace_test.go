package module

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	knowledgecontract "github.com/domainry/domainry-knowledge-sdk/contract"
	"github.com/domainry/domainry-knowledge-sdk/modulehost"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	ormdriver "github.com/domainry/domainry-orm/driver"
	ormsqlite "github.com/domainry/domainry-orm/sqlite"
	_ "modernc.org/sqlite"
)

type monitoringTraceHost struct {
	database *sql.DB
	dialect  modulehost.Dialect
	profile  ormdriver.Profile
}

func (host monitoringTraceHost) Database() modulehost.Database { return host.database }
func (host monitoringTraceHost) Dialect() modulehost.Dialect   { return host.dialect }
func (host monitoringTraceHost) Migrations() modulehost.MigrationRegistrar {
	return monitoringTraceRegistrar{database: host.database}
}
func (host monitoringTraceHost) Profile() ormdriver.Profile { return host.profile }

type monitoringTraceRegistrar struct{ database *sql.DB }

func (monitoringTraceRegistrar) Driver() string { return "sqlite" }
func (monitoringTraceRegistrar) Schema() string { return "" }
func (registrar monitoringTraceRegistrar) ApplyOwnedMigrations(ctx context.Context, _ string, migrations []modulehost.SchemaMigration) error {
	for _, migration := range migrations {
		for _, statement := range migration.Statements {
			if _, err := registrar.database.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestModuleBindingExposesKnowledgeTraceDetailResolver(t *testing.T) {
	database, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	dialect, err := ormdialect.New(ormdialect.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := NewFactory().OpenModule(t.Context(), knowledgecontract.ApplicationRef{RuntimeID: "runtime-a"}, monitoringTraceHost{database: database, dialect: dialect.WithSchema(""), profile: ormsqlite.NewProfile()})
	if err != nil {
		t.Fatal(err)
	}
	defer binding.Close(t.Context())
	monitoringBinding, ok := binding.(interface {
		MonitoringProvider() monitoringmodulehost.Provider
	})
	if !ok || monitoringBinding.MonitoringProvider() == nil {
		t.Fatal("Knowledge Module binding does not expose its Monitoring Provider")
	}
	if _, ok := monitoringBinding.MonitoringProvider().(monitoringmodulehost.TraceDetailResolver); !ok {
		t.Fatal("Knowledge Module monitoring bridge does not expose source-owned Trace details")
	}
}
