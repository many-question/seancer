package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/many-question/seancer/internal/ops"
)

var version = "dev"
var commit = "unknown"

func run(ctx context.Context, args []string, in io.Reader, out io.Writer, tty bool) int {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		fmt.Fprintf(out, "seancer-ops %s (commit %s)\n", version, commit)
		return 0
	}
	return ops.Run(ctx, args, in, out, tty, ops.SSH{})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	info, err := os.Stdout.Stat()
	tty := err == nil && info.Mode()&os.ModeCharDevice != 0
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, tty)
	stop()
	os.Exit(code)
}
