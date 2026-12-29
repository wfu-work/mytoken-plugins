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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plug := NewOtelPlugin()
	defer plug.Close()

	srv := sidecar.NewServer(os.Stdin, os.Stdout, plug.Handler())
	srv.HandleGatewayEvent(plug.EvaluateEvent)
	srv.HandleHTTP(plug.HandleHTTP)

	if err := srv.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", PluginID, err)
		os.Exit(1)
	}
}
