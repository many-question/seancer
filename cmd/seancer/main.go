package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/many-question/seancer/internal/client/cli"
)

var version = "dev"
var commit = "unknown"

func main() {
	st, err := os.Stdout.Stat()
	tty := err == nil && st.Mode()&os.ModeCharDevice != 0
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, tty, version, commit)
	stop()
	os.Exit(code)
}
