package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/many-question/seancer/internal/ops"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	info, err := os.Stdout.Stat()
	tty := err == nil && info.Mode()&os.ModeCharDevice != 0
	code := ops.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, tty, ops.SSH{})
	stop()
	os.Exit(code)
}
