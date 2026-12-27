package batch

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// Worker は定期的な死活監視と、失効・予約開始・順番待ち割当をそれぞれ独立して駆動する。
type Worker struct {
	svc               *usecase.Server
	healthInterval    time.Duration
	reconcileInterval time.Duration
	logger            *slog.Logger
}

// NewWorker はバックグラウンドワーカーを生成する。
func NewWorker(svc *usecase.Server, healthInterval, reconcileInterval time.Duration, logger *slog.Logger) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	return &Worker{
		svc:               svc,
		healthInterval:    healthInterval,
		reconcileInterval: reconcileInterval,
		logger:            logger,
	}
}

// Run は ctx がキャンセルされるまで定期処理を並列に実行する。
// 死活監視が中継役のタイムアウトで遅れても、失効や予約開始の切断を止めないよう別 goroutine で動かす。
func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		w.runReconcileLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		w.runHealthLoop(ctx)
	}()
	wg.Wait()
}

func (w *Worker) runReconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(w.reconcileInterval)
	defer ticker.Stop()

	w.reconcileOnce(ctx, "起動時の貸出調整に失敗した")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.reconcileOnce(ctx, "定期の貸出調整に失敗した")
		}
	}
}

func (w *Worker) reconcileOnce(ctx context.Context, errMsg string) {
	events, err := w.svc.Reconcile(ctx)
	if err != nil {
		w.logger.Error(errMsg, "err", err)
		return
	}
	for _, ev := range events {
		w.logger.Info("貸出を終了した", "lease_id", ev.LeaseID, "device_id", ev.DeviceID, "status", ev.Status, "reason", ev.Reason)
	}
}

func (w *Worker) runHealthLoop(ctx context.Context) {
	ticker := time.NewTicker(w.healthInterval)
	defer ticker.Stop()

	if err := w.svc.RunHealthChecks(ctx); err != nil && ctx.Err() == nil {
		w.logger.Error("起動時の死活監視に失敗した", "err", err)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.svc.RunHealthChecks(ctx); err != nil && ctx.Err() == nil {
				w.logger.Error("定期の死活監視に失敗した", "err", err)
			}
		}
	}
}
