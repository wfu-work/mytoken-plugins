package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	plug := NewMailNotifyPlugin()
	if err := sidecar.ServeStdio(ctx, plug.Handler()); err != nil {
		log.New(os.Stderr, "mail-notify: ", log.LstdFlags).Println(err)
		os.Exit(1)
	}
}
