package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/gateway"
	"github.com/alexandrmotologa/flowweaver/internal/store"
)

const version = "0.1.0"

func main() {
	loadDotEnv(".env")

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "serve":
		err = runServe(args)
	case "stats":
		err = runStats(args)
	case "replay":
		err = runReplay(args)
	case "version":
		fmt.Printf("flowweaver %s\n", version)
		return
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`flowweaver - Self-hosted n8n webhook governance and reliability gateway

Usage:
  flowweaver <command> [flags]

Commands:
  serve     Start the HTTP proxy, simulator receiver, and embedded Dark Ops console
  stats     Print SQLite WAL telemetry, circuit breaker states, and dedup savings
  replay    Replay a DLQ item (--id) or all pending items (--all-pending)
  version   Print version information
`)
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBoolOrDefault(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func envFloatOrDefault(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func resolveHMACSecret(flagVal string) ([]byte, error) {
	sec := strings.TrimSpace(flagVal)
	if sec == "" {
		sec = strings.TrimSpace(os.Getenv("FLOWWEAVER_HMAC_SECRET"))
	}
	if sec == "" || sec == "replace-with-32-byte-random-hex-secret" {
		gen, err := store.NewRandomHex(32)
		if err != nil {
			return nil, err
		}
		fmt.Fprintln(os.Stderr, "[flowweaver] notice: FLOWWEAVER_HMAC_SECRET not set; generated ephemeral session key")
		return []byte(gen), nil
	}
	return []byte(sec), nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", envOrDefault("FLOWWEAVER_ADDR", "127.0.0.1:8090"), "HTTP listen address")
	dbPath := fs.String("db", envOrDefault("FLOWWEAVER_DB_PATH", "./flowweaver.db"), "SQLite WAL database path")
	hmacFlag := fs.String("hmac-secret", "", "HMAC-SHA256 signing secret (defaults to FLOWWEAVER_HMAC_SECRET)")
	allowLocal := fs.Bool("allow-local-targets", envBoolOrDefault("FLOWWEAVER_ALLOW_LOCAL_TARGETS", false), "Allow forwarding to loopback/private n8n targets")
	noSeed := fs.Bool("no-seed", false, "Skip seeding default demo workflows when database is empty")
	if err := fs.Parse(args); err != nil {
		return err
	}

	secret, err := resolveHMACSecret(*hmacFlag)
	if err != nil {
		return err
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	baseURL := "http://" + *addr
	if strings.HasPrefix(*addr, ":") {
		baseURL = "http://127.0.0.1" + *addr
	} else if strings.HasPrefix(*addr, "0.0.0.0:") {
		baseURL = "http://127.0.0.1:" + strings.TrimPrefix(*addr, "0.0.0.0:")
	}

	ctx := context.Background()
	if !*noSeed {
		if err := st.SeedDefaultWorkflows(ctx, baseURL, time.Now().UTC()); err != nil {
			return fmt.Errorf("seed workflows: %w", err)
		}
	}

	srv := gateway.NewServer(st, gateway.Config{
		HMACSecret:        secret,
		AdminToken:        strings.TrimSpace(os.Getenv("FLOWWEAVER_ADMIN_TOKEN")),
		AllowLocalTargets: *allowLocal,
		RateLimitRPS:      envFloatOrDefault("FLOWWEAVER_RATE_LIMIT_RPS", 50),
		RateLimitBurst:    envFloatOrDefault("FLOWWEAVER_RATE_LIMIT_BURST", 100),
	})

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		fmt.Printf("[flowweaver] listening on %s (console: %s, allow_local_targets=%v)\n", *addr, baseURL, *allowLocal)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-sigCh:
		fmt.Printf("\n[flowweaver] shutting down (%s)...\n", sig)
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutCtx)
	}
}

func runStats(args []string) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	dbPath := fs.String("db", envOrDefault("FLOWWEAVER_DB_PATH", "./flowweaver.db"), "SQLite WAL database path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	sum, err := st.GetDashboardSummary(context.Background(), time.Now().UTC())
	if err != nil {
		return err
	}

	fmt.Printf("FlowWeaver Telemetry Summary\n")
	fmt.Printf("Workflows: %d | Open Breakers: %d | Half-Open: %d\n", sum.TotalWorkflows, sum.OpenBreakers, sum.HalfOpenBreakers)
	fmt.Printf("Dedup Suppressed: %d ($%.4f saved)\n", sum.DedupSuppressedTotal, float64(sum.DedupSavedMicroUSD)/1_000_000)
	fmt.Printf("Spend: $%.4f (1h) / $%.4f (24h)\n", float64(sum.HourlySpendMicroUSD)/1_000_000, float64(sum.DailySpendMicroUSD)/1_000_000)
	fmt.Printf("Queues: %d Pending DLQ | %d Held Budget | %d Awaiting Approval\n\n", sum.PendingDLQTotal, sum.HeldBudgetTotal, sum.PendingApprovalsTotal)

	for _, wf := range sum.Workflows {
		fmt.Printf("- %-22s state=%-9s 1h=$%.4f/$%.2f dlq=%d held=%d approvals=%d dedup=%d\n",
			wf.Slug, wf.BreakerState,
			float64(wf.HourlySpendMicroUSD)/1_000_000,
			float64(wf.HourlyCapMicroUSD)/1_000_000,
			wf.PendingDLQCount, wf.HeldBudgetCount, wf.PendingApprovalsCount, wf.DedupSuppressedCount)
	}
	return nil
}

func runReplay(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	dbPath := fs.String("db", envOrDefault("FLOWWEAVER_DB_PATH", "./flowweaver.db"), "SQLite WAL database path")
	id := fs.String("id", "", "Specific DLQ event ID to replay")
	allPending := fs.Bool("all-pending", false, "Replay all pending DLQ events")
	bypassBreaker := fs.Bool("bypass-breaker", false, "Bypass circuit breaker during replay")
	allowLocal := fs.Bool("allow-local-targets", envBoolOrDefault("FLOWWEAVER_ALLOW_LOCAL_TARGETS", false), "Allow forwarding to loopback/private targets")
	hmacFlag := fs.String("hmac-secret", "", "HMAC-SHA256 signing secret")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *id == "" && !*allPending {
		return errors.New("specify --id <dlq_id> or --all-pending")
	}

	secret, err := resolveHMACSecret(*hmacFlag)
	if err != nil {
		return err
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	srv := gateway.NewServer(st, gateway.Config{
		HMACSecret:        secret,
		AllowLocalTargets: *allowLocal,
	})
	ctx := context.Background()

	if *id != "" {
		res, err := srv.DLQReplayer().ReplayOne(ctx, *id, *bypassBreaker)
		if err != nil && res == nil {
			return err
		}
		fmt.Printf("DLQ %s -> status=%s http=%d latency=%dms err=%s\n", res.DLQID, res.Status, res.HTTPStatus, res.LatencyMS, res.Error)
		return nil
	}

	batch, err := srv.DLQReplayer().ReplayBatch(ctx, nil, store.DLQPending, *bypassBreaker)
	if err != nil {
		return err
	}
	fmt.Printf("Batch replay complete: total=%d succeeded=%d failed=%d blocked=%d\n", batch.Total, batch.Succeeded, batch.Failed, batch.Blocked)
	return nil
}
