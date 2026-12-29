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
	defer plugin.Close()

	if err := sidecar.ServeStdio(ctx, plugin.Handler()); err != nil {
		fmt.Fprintf(os.Stderr, "mytoken-provider-codex-cli: %v\n", err)
		os.Exit(1)
	}
}
