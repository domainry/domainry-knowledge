package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	knowledgehttpapi "github.com/domainry/domainry-connectors/providers/knowledge_base/http_api"
	"github.com/domainry/domainry-foundation/logging"
	"github.com/domainry/domainry-foundation/processhost"
	identitymodule "github.com/domainry/domainry-identity/module"
	knowledgecontract "github.com/domainry/domainry-knowledge-sdk/contract"
	knowledgeprovider "github.com/domainry/domainry-knowledge-sdk/provider"
	knowledgeassembly "github.com/domainry/domainry-knowledge/internal/assembly/module"
	product "github.com/domainry/domainry-knowledge/internal/assembly/saas/product"
	monitoringsdk "github.com/domainry/domainry-monitoring-sdk"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
	monitoringopenmetrics "github.com/domainry/domainry-monitoring-sdk/openmetrics"
	monitoringtargethttp "github.com/domainry/domainry-monitoring-sdk/targethttp"
)

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() (runErr error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	observability, err := processhost.Open(ctx, processhost.Config{ServiceName: "domainry-knowledge"})
	if err != nil {
		return err
	}
	started := false
	startupFailure := logging.Failure{Stage: "configuration_validate"}
	defer func() {
		if !started && runErr != nil {
			observability.StartFailed(context.Background(), runErr, startupFailure)
			runErr = errors.Join(runErr, observability.Close(context.Background(), nil))
			return
		}
		runErr = observability.Finish(context.Background(), nil, runErr)
	}()
	runtimeID := environmentValue("KNOWLEDGE_RUNTIME_ID", "knowledge")
	workspaceID := environmentValue("KNOWLEDGE_WORKSPACE_ID", "knowledge-workspace")
	applicationKey := environmentValue("KNOWLEDGE_APPLICATION_KEY", "knowledge")
	databasePath := environmentValue("KNOWLEDGE_DATABASE_PATH", "data/knowledge.db")
	storagePath := environmentValue("KNOWLEDGE_STORAGE_PATH", "data/knowledge-storage")
	frontendPath := environmentValue("KNOWLEDGE_FRONTEND_PATH", "frontend/app-dist")
	var documentUploadIdleTimeout time.Duration
	if raw := strings.TrimSpace(os.Getenv("KNOWLEDGE_DOCUMENT_UPLOAD_IDLE_TIMEOUT")); raw != "" {
		parsed, parseErr := time.ParseDuration(raw)
		if parseErr != nil {
			return fmt.Errorf("KNOWLEDGE_DOCUMENT_UPLOAD_IDLE_TIMEOUT must be a duration: %w", parseErr)
		}
		documentUploadIdleTimeout = parsed
	}
	address := strings.TrimSpace(os.Getenv("KNOWLEDGE_HTTP_ADDR"))
	if address == "" {
		address = "127.0.0.1:8092"
	}
	origin := environmentValue("KNOWLEDGE_ORIGIN", "http://127.0.0.1:8092")
	adminPassword := strings.TrimSpace(os.Getenv("KNOWLEDGE_ADMIN_PASSWORD"))
	if adminPassword == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production") {
			return fmt.Errorf("KNOWLEDGE_ADMIN_PASSWORD is required in production")
		}
		adminPassword = "Knowledge@2026!"
	}
	if _, err = os.Stat(filepath.Join(frontendPath, "index.html")); err != nil {
		return fmt.Errorf("Knowledge frontend is not built at %s: %w", frontendPath, err)
	}
	providerConfig := knowledgeprovider.ConfigFromEnvironment()
	providerConfig.RuntimeID = runtimeID
	var providerFactory knowledgeprovider.Factory
	if providerConfig.Configured() {
		if strings.TrimSpace(providerConfig.WorkspaceID) == "" {
			providerConfig.WorkspaceID = workspaceID
		}
		providerFactory = knowledgeassembly.NewProviderFactory(knowledgehttpapi.New)
	}
	startupFailure = logging.Failure{Stage: "product_initialize"}
	service, err := product.Open(ctx, product.Options{
		RuntimeID: runtimeID, WorkspaceID: workspaceID, ApplicationKey: applicationKey,
		DatabasePath: databasePath, StoragePath: storagePath, Origin: origin, Files: os.DirFS(frontendPath),
		Identity:       identitymodule.OptionsFromEnvironment(),
		Knowledge:      knowledgecontract.Options{DocumentUploadIdleTimeout: documentUploadIdleTimeout},
		ProviderConfig: providerConfig, ProviderFactory: providerFactory,
		AdminLogin: environmentValue("KNOWLEDGE_ADMIN_LOGIN", "admin@knowledge.local"),
		AdminName:  environmentValue("KNOWLEDGE_ADMIN_NAME", "Knowledge Admin"), AdminPassword: adminPassword,
	})
	if err != nil {
		return fmt.Errorf("open Knowledge product: %w", err)
	}
	defer service.Close(context.Background())
	monitoringProvider := service.MonitoringProvider()
	if monitoringProvider == nil {
		return errors.New("Knowledge monitoring provider is unavailable")
	}
	monitoringHost := standaloneMonitoringHost{
		identity: monitoringcontract.Identity{ServiceName: "domainry-knowledge", ServiceVersion: strings.TrimSpace(os.Getenv("DOMAINRY_SERVICE_VERSION"))},
		provider: monitoringProvider,
	}
	if monitoringHost.identity.ServiceVersion == "" {
		monitoringHost.identity.ServiceVersion = "dev"
	}
	if err = observability.RegisterMetricsProvider(processhost.MetricsProviderFunc(func(metricsCtx context.Context, writer io.Writer) error {
		return monitoringopenmetrics.WriteHost(metricsCtx, writer, runtimeID, monitoringHost)
	})); err != nil {
		return err
	}
	operationsToken := strings.TrimSpace(os.Getenv("KNOWLEDGE_OPERATIONS_ACCESS_TOKEN"))
	if operationsToken == "" {
		return errors.New("KNOWLEDGE_OPERATIONS_ACCESS_TOKEN is required")
	}
	monitoringTarget, err := monitoringtargethttp.New(monitoringtargethttp.Config{Application: monitoringsdk.ApplicationRef{RuntimeID: runtimeID}, Host: monitoringHost, Token: operationsToken})
	if err != nil {
		return err
	}
	server := &http.Server{Addr: address, Handler: knowledgeHTTPHandler(service.Handler(), monitoringTarget.Routes(), observability), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	startupFailure = logging.Failure{Stage: "listener_bind", Dependency: "public_listener"}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	started = true
	observability.Started(ctx, map[string]any{"listener_group": "public"})
	select {
	case err = <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		observability.Stopping(context.Background(), map[string]any{"reason": "signal"})
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

type standaloneMonitoringHost struct {
	identity monitoringcontract.Identity
	provider monitoringmodulehost.Provider
}

func (host standaloneMonitoringHost) Identity() monitoringcontract.Identity { return host.identity }
func (host standaloneMonitoringHost) Providers() []monitoringmodulehost.Provider {
	return []monitoringmodulehost.Provider{host.provider}
}

func knowledgeHTTPHandler(public, operations http.Handler, observability *processhost.Host) http.Handler {
	if public == nil {
		public = http.NotFoundHandler()
	}
	if operations == nil {
		operations = http.NotFoundHandler()
	}
	if observability != nil {
		public = observability.Handler("public", public)
		operations = observability.Handler("ops", operations)
	}
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/metrics", monitoringsdk.InternalDescriptorPath, monitoringsdk.InternalSnapshotPath:
			operations.ServeHTTP(response, request)
		default:
			public.ServeHTTP(response, request)
		}
	})
}

func environmentValue(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
