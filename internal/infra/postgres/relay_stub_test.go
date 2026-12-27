package postgres_test

import (
	"context"
	"io"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type pgRelayStub struct{}

func (pgRelayStub) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}

func (pgRelayStub) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}

func (pgRelayStub) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	return nil, domain.ErrNotFound
}
