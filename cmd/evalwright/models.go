package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/blashkar/evalwright/internal/ollama"
	"github.com/blashkar/evalwright/internal/openai"
)

func newModelsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "models",
		Short: "List the models you can use, as you'd write them in a suite",
		Long: "List the models installed in Ollama and, if " + openai.BaseURLEnv +
			" is set, the models the OpenAI-compatible server serves.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			server, err := openai.FromEnv()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if err := listOllama(cmd.Context(), out); err != nil {
				if server == nil {
					return err
				}
				// The OpenAI-compatible server may be the only one in use,
				// so Ollama being unreachable doesn't stop it being listed.
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: listing Ollama's models: %v\n", err)
			}
			if server == nil {
				return nil
			}
			fmt.Fprintln(out)
			return listOpenAI(cmd.Context(), out, server)
		},
	}
}

func listOllama(ctx context.Context, out io.Writer) error {
	client, err := ollama.FromEnv()
	if err != nil {
		return err
	}
	models, err := client.List(ctx)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		fmt.Fprintf(out, "No models installed in Ollama at %s. Try: ollama pull llama3.2:3b\n", client.Host())
		return nil
	}

	slices.SortFunc(models, func(a, b ollama.Model) int { return strings.Compare(a.Name, b.Name) })
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tPARAMS\tQUANT\tSIZE\tMODIFIED")
	for _, m := range models {
		fmt.Fprintf(tw, "ollama:%s\t%s\t%s\t%.1f GB\t%s\n",
			m.Name, m.Details.ParameterSize, m.Details.QuantizationLevel,
			float64(m.Size)/1e9, m.ModifiedAt.Format(time.DateOnly))
	}
	return tw.Flush()
}

func listOpenAI(ctx context.Context, out io.Writer, server *openai.Client) error {
	models, err := server.Models(ctx)
	if err != nil {
		return fmt.Errorf("listing the models at %s: %w", server.BaseURL(), err)
	}
	if len(models) == 0 {
		fmt.Fprintf(out, "The server at %s lists no models.\n", server.BaseURL())
		return nil
	}
	slices.SortFunc(models, func(a, b openai.Model) int { return strings.Compare(a.ID, b.ID) })
	fmt.Fprintln(out, "MODEL")
	for _, m := range models {
		fmt.Fprintf(out, "openai:%s\n", m.ID)
	}
	return nil
}
