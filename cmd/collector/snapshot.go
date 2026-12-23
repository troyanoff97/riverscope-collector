package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func snapshot(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	dir := fs.String("out", "", "Directory for short-lived YouTube channel snapshots")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || fs.NArg() != 0 {
		return errors.New("supply -out DIR")
	}
	return exportFeeds(ctx, *dir, upstreamClient())
}

func exportFeeds(ctx context.Context, dir string, c *http.Client) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	p := newProvider("youtube", "", "", c)
	var failures []error
	for _, key := range []string{"poker", "cs2"} {
		items, err := p.channelFeed(ctx, channels[key])
		if err != nil {
			failures = append(failures, fmt.Errorf("%s feed: %w", key, err))
			continue
		}
		result := feed{Mode: "atom", Source: "youtube", Items: items, FetchedAt: time.Now().UTC()}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		name := "youtube-" + key + ".json"
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file+".tmp", append(data, '\n'), 0644); err != nil {
			return err
		}
		if err := os.Rename(file+".tmp", file); err != nil {
			return err
		}
		slog.Info("snapshot", "file", name, "items", len(items))
	}
	return errors.Join(failures...)
}
