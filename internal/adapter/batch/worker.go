package batch

import (
	"context"
	"log/slog"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// Worker は定期的な死活監視と、失効・予約開始・順番待ち割当を駆動する。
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

// Run は ctx がキャンセルされるまで定期処理を実行する。
func (w *Worker) Run(ctx context.Context) {
	healthTicker := time.NewTicker(w.healthInterval)
	reconcileTicker := time.NewTicker(w.reconcileInterval)
	defer healthTicker.Stop()
	defer reconcileTicker.Stop()

	// 起動直後に 1 回だけ状態を整える
	if _, err := w.svc.Reconcile(ctx); err != nil {
		w.logger.Error("起動時の貸出調整に失敗した", "err", err)
	}
	if err := w.svc.RunHealthChecks(ctx); err != nil {
		w.logger.Error("起動時の死活監視に失敗した", "err", err)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-reconcileTicker.C:
			events, err := w.svc.Reconcile(ctx)
			if err != nil {
				w.logger.Error("定期の貸出調整に失敗した", "err", err)
				continue
			}
			for _, ev := range events {
				w.logger.Info("貸出を終了した", "lease_id", ev.LeaseID, "device_id", ev.DeviceID, "status", ev.Status, "reason", ev.Reason)
			}
		case <-healthTicker.C:
			if err := w.svc.RunHealthChecks(ctx); err != nil {
				w.logger.Error("定期の死活監視に失敗した", "err", err)
			}
		}
	}
}
