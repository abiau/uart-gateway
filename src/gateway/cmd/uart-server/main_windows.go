package main

import (
	"context"
	"os"
	"os/signal"

	"uart-gateway/factory"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := factory.RunServer(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
