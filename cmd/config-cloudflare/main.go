// config-cloudflare scrapes Cloudflare for config-db. Install it in
// CONFIG_PLUGINS_DIR or on $PATH, under this name.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/flanksource/config-db/cmd/config-cloudflare/cloudflare"
	"github.com/flanksource/config-db/live/protocol"
)

func main() {
	if err := protocol.Serve(context.Background(), cloudflare.Scraper{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
