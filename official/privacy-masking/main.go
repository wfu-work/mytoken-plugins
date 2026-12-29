package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	plug := NewPrivacyMaskingPlugin()
	srv := sidecar.NewServer(os.Stdin, os.Stdout, plug.Handler())
	srv.HandleGatewayEvent(plug.EvaluateEvent)
	if err := srv.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%s: sidecar exited with error: %v\n", PluginID, err)
		os.Exit(1)
	}
}
