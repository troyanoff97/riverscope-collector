package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("collector", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			if len(args) == 1 {
				return serve(ctx)
			}
		case "snapshot":
			return snapshot(ctx, args[1:])
		case "fetch":
			return fetch(ctx, args[1:])
		}
	}
	return fmt.Errorf("usage: collector serve | collector snapshot -out DIR | collector fetch -url URL -out FILE [-source NAME] [-sha256 HEX]")
}
