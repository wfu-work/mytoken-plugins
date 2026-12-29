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

	plugin := NewPlugin()
	if err := sidecar.ServeStdio(ctx, plugin.Handler()); err != nil {
		fmt.Fprintf(os.Stderr, "%s: sidecar exited with error: %v\n", PluginID, err)
		os.Exit(1)
	}
}
