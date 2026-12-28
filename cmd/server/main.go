package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/batch"
	httpadapter "github.com/k-wa-wa/nuage-device-farm/internal/adapter/http"
	"github.com/k-wa-wa/nuage-device-farm/internal/config"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/postgres"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/relayclient"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("予約サーバーの起動に失敗した", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.LoadServerConfig()
	if err != nil {
		return err
	}
	policy, err := config.LoadPolicyFile(cfg.PolicyPath)
	if err != nil {
		return err
	}
	callers, err := config.LoadCallersFile(cfg.CallersPath)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := postgres.Connect(ctx, cfg.PostgresDSN)
	if err != nil {
		return err
	}
	defer pool.Close()

	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := postgres.Migrate(ctx, pool); err != nil {
			return err
		}
		logger.Info("マイグレーションが完了した")
		return nil
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		return err
	}

	deviceRepo := postgres.NewDeviceRepo(pool)
	leaseRepo := postgres.NewLeaseRepo(pool)
	resRepo := postgres.NewReservationRepo(pool)
	relayClient := relayclient.NewClient(policy, cfg.RelayJWTFile, cfg.RelayURLOverride)
	fwdHub := hub.New()
	verifier := spiffe.NewVerifier(cfg.SPIFFEJWKSURL, cfg.SPIFFEJWTAudience)

	svc := usecase.NewServer(deviceRepo, leaseRepo, resRepo, relayClient, fwdHub, verifier, usecase.ServerOptions{
		Policy:        policy,
		Callers:       callers,
		IdleTTL:       cfg.LeaseIdleTTL,
		QueueWaitTTL:  cfg.QueueWaitTTL,
		QueueClaimTTL: cfg.QueueClaimTTL,
		Logger:        logger,
	})

	worker := batch.NewWorker(svc, cfg.HealthInterval, cfg.ReconcileInterval, logger)
	go worker.Run(ctx)

	router := httpadapter.NewRouter(svc, cfg.StaticDir)
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("予約サーバーを起動する", "addr", cfg.ListenAddr, "audience", cfg.SPIFFEJWTAudience)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	}
}
