package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/liberzon/pgblame-agent/internal/agent"
	"github.com/liberzon/pgblame-agent/internal/buffer"
	"github.com/liberzon/pgblame-agent/internal/collector"
	"github.com/liberzon/pgblame-agent/internal/config"
	"github.com/liberzon/pgblame-agent/internal/sender"
)

// version is overridden at link time via -X main.version=<tag>.
// Default reflects an in-tree dev build.
var version = "0.1.0-dev"

func main() {
	root := &cobra.Command{
		Use:           "pgblame",
		Short:         "pgblame agent — sample pg_stat_statements and ship deltas to the dashboard",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	root.AddCommand(runCmd())
	root.AddCommand(testConnectionCmd())
	root.AddCommand(versionCmd())

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Println(version)
		},
	}
}

func testConnectionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test-connection",
		Short: "Verify the database is reachable and pg_stat_statements is readable",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.FromEnv()
			if err != nil {
				return err
			}
			if err := cfg.RequireDatabaseURL(); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
			defer cancel()

			c, err := collector.New(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer c.Close()

			ext, can, err := c.Ping(ctx)
			if err != nil {
				return err
			}
			if !ext {
				fmt.Fprintln(os.Stderr, "✗ pg_stat_statements is not enabled.")
				fmt.Fprintln(os.Stderr, "  Run as a superuser: CREATE EXTENSION pg_stat_statements;")
				fmt.Fprintln(os.Stderr, "  (Supabase: dashboard → Database → Extensions → enable 'pg_stat_statements'.)")
				os.Exit(2)
			}
			if !can {
				fmt.Fprintln(os.Stderr, "✗ pg_stat_statements is enabled but this role can't read it.")
				fmt.Fprintln(os.Stderr, "  Grant pg_read_all_stats to the agent's role:")
				fmt.Fprintln(os.Stderr, "    GRANT pg_read_all_stats TO <role>;")
				os.Exit(2)
			}
			fmt.Println("✓ database reachable, pg_stat_statements readable")

			// If a token is configured, also verify the dashboard accepts it.
			if cfg.Token != "" {
				s := sender.New(cfg.DashboardURL, cfg.Token, version)
				if err := s.Health(ctx); err != nil {
					fmt.Fprintf(os.Stderr, "✗ dashboard health check failed: %v\n", err)
					os.Exit(2)
				}
				fmt.Println("✓ dashboard reachable, token accepted")
			}
			return nil
		},
	}
}

func runCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Sample pg_stat_statements on a timer and ship deltas to the dashboard",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.FromEnv()
			if err != nil {
				return err
			}
			if err := cfg.RequireDatabaseURL(); err != nil {
				return err
			}

			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()

			c, err := collector.New(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer c.Close()

			buf, err := buffer.Open(cfg.DataDir)
			if err != nil {
				return fmt.Errorf("open buffer: %w", err)
			}
			defer buf.Close()

			var snd *sender.Sender
			if cfg.Token != "" {
				snd = sender.New(cfg.DashboardURL, cfg.Token, version)
			} else {
				log.Printf("PGBLAME_TOKEN not set — running in dry-run mode (no upload)")
			}

			a := &agent.Agent{
				Collector:    c,
				Buffer:       buf,
				Sender:       snd,
				Interval:     cfg.SampleInterval,
				AgentVersion: version,
			}
			log.Printf("pgblame-agent %s starting; interval=%s buffer=%s",
				version, cfg.SampleInterval, buf.Path())
			return a.Run(ctx)
		},
	}
}
