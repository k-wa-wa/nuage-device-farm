package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/k-wa-wa/nuage-device-farm/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	os.Exit(code)
}
