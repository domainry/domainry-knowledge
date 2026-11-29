package module

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	workerplatform "github.com/domainry/domainry-foundation/worker"
	"github.com/domainry/domainry-knowledge-sdk/contract"
	application "github.com/domainry/domainry-knowledge/internal/application/knowledge"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
)

// supervisedService is the process-composition boundary for Knowledge
// background work. The application service owns business ticks and durable
// state; Foundation owns goroutines, recovery, panic handling, metrics and the
// single operational failure event.
type supervisedService struct {
	*application.Service
	implementation *application.Service

	startOnce     sync.Once
	closeOnce     sync.Once
	cancel        context.CancelFunc
	done          <-chan struct{}
	workerRunning atomic.Bool
}

func newSupervisedService(implementation *application.Service) contract.Service {
	return &supervisedService{Service: implementation, implementation: implementation}
}

func (service *supervisedService) Start(parent context.Context) {
	service.startOnce.Do(func() {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithCancel(parent)
		service.cancel = cancel
		done := make([]<-chan struct{}, 0, 3)
		interval := service.implementation.DocumentWorkerInterval()
		if interval <= 0 {
			interval = 2 * time.Second
		}
		maxInterval := interval * 16
		if maxInterval < 30*time.Second {
			maxInterval = 30 * time.Second
		}
		if service.implementation.DocumentWorkerEnabled() {
			service.workerRunning.Store(true)
			done = append(done, workerplatform.StartWakeableAdaptiveLoop(
				ctx,
				workerplatform.Identity{Owner: "knowledge", Name: "document"},
				interval,
				maxInterval,
				service.implementation.DocumentWorkerWakeups(),
				func(tickCtx context.Context) (workerplatform.TickResult, error) {
					result, err := service.implementation.KnowledgeDocumentWorkerTick(tickCtx)
					return workerplatform.TickResult{Worked: result.Worked, ProcessedCount: result.ProcessedCount}, err
				},
			))
		}
		webhookInterval := service.implementation.WebhookWorkerInterval()
		if webhookInterval <= 0 {
			webhookInterval = 2 * time.Second
		}
		webhookMaxInterval := webhookInterval * 16
		if webhookMaxInterval < 30*time.Second {
			webhookMaxInterval = 30 * time.Second
		}
		if service.implementation.WebhookWorkerEnabled() {
			done = append(done, workerplatform.StartWakeableAdaptiveLoop(
				ctx,
				workerplatform.Identity{Owner: "knowledge", Name: "webhook"},
				webhookInterval,
				webhookMaxInterval,
				service.implementation.WebhookWorkerWakeups(),
				func(tickCtx context.Context) (workerplatform.TickResult, error) {
					result, err := service.implementation.KnowledgeWebhookWorkerTick(tickCtx)
					return workerplatform.TickResult{Worked: result.Worked, ProcessedCount: result.ProcessedCount}, err
				},
			))
		}
		aiInterval := service.implementation.AIWorkerInterval()
		if aiInterval <= 0 {
			aiInterval = 2 * time.Second
		}
		aiMaxInterval := aiInterval * 16
		if aiMaxInterval < 30*time.Second {
			aiMaxInterval = 30 * time.Second
		}
		if service.implementation.AIWorkerEnabled() {
			done = append(done, workerplatform.StartWakeableAdaptiveLoop(
				ctx,
				workerplatform.Identity{Owner: "knowledge", Name: "ai"},
				aiInterval,
				aiMaxInterval,
				service.implementation.AIWorkerWakeups(),
				func(tickCtx context.Context) (workerplatform.TickResult, error) {
					result, err := service.implementation.KnowledgeAIWorkerTick(tickCtx)
					return workerplatform.TickResult{Worked: result.Worked, ProcessedCount: result.ProcessedCount}, err
				},
			))
		}
		service.done = workerplatform.Join(done...)
	})
}

func (service *supervisedService) Close() {
	service.closeOnce.Do(func() {
		service.workerRunning.Store(false)
		if service.cancel != nil {
			service.cancel()
		}
		if service.done != nil {
			<-service.done
		}
		service.implementation.Close()
	})
}

func (service *supervisedService) monitoringRuntimeSnapshot() monitoringmodel.RuntimeSnapshot {
	snapshot := service.implementation.MonitoringRuntimeSnapshot()
	snapshot.WorkerRunning = service.workerRunning.Load()
	return snapshot
}
