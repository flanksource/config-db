package cmd

import (
	"fmt"

	"github.com/flanksource/duty"
	"github.com/flanksource/duty/shutdown"
	"github.com/spf13/cobra"

	"github.com/flanksource/config-db/graph"
)

var Graph = &cobra.Command{
	Use:   "graph",
	Short: "The catalog's hierarchy as Cedar entities",
}

var graphServe = &cobra.Command{
	Use:   "serve",
	Short: "Answer a host's JSON-RPC requests on stdin and stdout, until stdin closes",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, closer, err := duty.Start(app, duty.ClientOnly)
		if err != nil {
			return fmt.Errorf("failed to initialize db: %w", err)
		}
		shutdown.AddHook(closer)
		return graph.Serve(ctx, rawVersion)
	},
}

func init() {
	Graph.AddCommand(graphServe)
	Root.AddCommand(Graph)
}
