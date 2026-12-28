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

	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/relayhttp"
	"github.com/k-wa-wa/nuage-device-farm/internal/config"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/mdns"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/tcpdial"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("中継役の起動に失敗した", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.LoadRelayConfig()
	if err != nil {
		return err
	}
	policy, err := config.LoadPolicyFile(cfg.PolicyPath)
	if err != nil {
		return err
	}
	if err := config.ValidateRelayPolicy(cfg, policy); err != nil {
		return err
	}

	netName := os.Getenv("NETWORK_NAME")
	if netName == "" {
		netName = "lan"
	}

	resolver := mdns.NewResolver(
		policy,
		cfg.MDNSScanCIDR,
		mdns.WithPort(cfg.MDNSPort),
		mdns.WithTimeout(cfg.MDNSTimeout),
		mdns.WithNetworkName(netName),
	)
	dialer := tcpdial.NewDialer(policy, cfg.DialTimeout)
	verifier := spiffe.NewVerifier(cfg.SPIFFEJWKSURL, cfg.SPIFFEJWTAudience)

	svc := usecase.NewRelay(policy, cfg.AllowedServerSPIFFEIDs, verifier, resolver, dialer, dialer)
	router := relayhttp.NewRouter(svc, netName)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("中継役を起動する", "addr", cfg.ListenAddr, "cidr", cfg.MDNSScanCIDR.String(), "audience", cfg.SPIFFEJWTAudience)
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
