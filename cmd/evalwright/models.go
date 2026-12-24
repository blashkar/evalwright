package main

import (
	"context"
	"errors"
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
	var timeout time.Duration
	cmd := &cobra.Command{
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
			if err := withTimeout(cmd.Context(), timeout, "listing Ollama's models", func(ctx context.Context) error {
				return listOllama(ctx, out)
			}); err != nil {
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
			return withTimeout(cmd.Context(), timeout, "listing the OpenAI-compatible server's models", func(ctx context.Context) error {
				return listOpenAI(ctx, out, server)
			})
		},
	}
	// A server that accepts connections but never answers would otherwise
	// make the command hang.
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "time limit for each server's list of models (0 for no limit)")
	return cmd
}

// withTimeout runs list with ctx limited to timeout, and says what timed
// out if the limit is reached. A timeout of 0 means no limit, as for run.
func withTimeout(ctx context.Context, timeout time.Duration, what string, list func(context.Context) error) error {
	if timeout <= 0 {
		return list(ctx)
	}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := list(limited)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%s timed out after %s", what, timeout)
	}
	return err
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
