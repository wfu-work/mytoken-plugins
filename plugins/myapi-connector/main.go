package main

import (
	"context"
	"fmt"
	"mytoken.dev/sdk/plugin-go/sidecar"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err := sidecar.ServeStdio(ctx, sidecar.Handler{
		UI:       page{},
		OnHealth: func(context.Context) error { return nil },
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
