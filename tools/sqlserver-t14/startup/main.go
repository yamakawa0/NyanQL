// T14-B-4/C-4 standalone SQLite rehearsal. This program never builds the product.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"os/signal"
	"t14.local/startup/internal/probe"
)

func main() {
	binary := flag.String("binary", "", "absolute path to the accepted executable")
	dir := flag.String("records", "", "directory containing the accepted build.json and manifest.json")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	result := probe.Run(ctx, *binary, *dir)
	if json.NewEncoder(os.Stdout).Encode(result) != nil || !result.Pass {
		os.Exit(1)
	}
}
