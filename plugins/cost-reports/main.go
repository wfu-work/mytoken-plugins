package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	plugin := NewCostReportsPlugin()
	if err := sidecar.ServeStdio(ctx, plugin.Handler()); err != nil && ctx.Err() == nil {
		log.Fatalf("cost-reports sidecar terminated: %v", err)
	}
}
