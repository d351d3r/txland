package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	maxOutboxLineBytes = 16 * 1024 * 1024
	initOutboxBufBytes = 64 * 1024
)

// OutboxEntry mirrors one committed Credential-Free Outbox line emitted by `txland outbox-pending`.
type OutboxEntry struct {
	ID             int64  `json:"id"`
	IdempotencyKey string `json:"idempotency_key"`
	Method         string `json:"method"`
	TargetURL      string `json:"target_url"`
	SecretRef      string `json:"secret_ref"`
	PayloadJSON    string `json:"payload_json"`
	Cost           int64  `json:"cost"`
}

// DeliverOptions configures delivery behavior.
type DeliverOptions struct {
	DryRun            bool
	AllowInsecureHTTP bool
	Out               io.Writer
}

func isBlockedIP(addr netip.Addr) bool {
	unmapped := addr.Unmap()
	return unmapped.IsLoopback() ||
		unmapped.IsPrivate() ||
		unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() ||
		unmapped.IsMulticast() ||
		unmapped.IsUnspecified()
}

// validateTargetURL enforces HTTPS and blocks private/loopback/link-local/metadata IP literals
// unless allowInsecure is explicitly enabled for local tests or demos.
func validateTargetURL(raw string, allowInsecure bool) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid target_url %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && !(allowInsecure && scheme == "http") {
		return fmt.Errorf("rejected target_url scheme %q (https required)", scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("rejected target_url %q: missing host", raw)
	}
	if allowInsecure {
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".local") {
		return fmt.Errorf("rejected localhost target_url host %q", host)
	}
	if addr, err := netip.ParseAddr(host); err == nil && isBlockedIP(addr) {
		return fmt.Errorf("rejected non-public target_url IP %q", host)
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func secureHTTPClient(base *http.Client, allowInsecure bool) *http.Client {
	c := http.Client{Timeout: 10 * time.Second}
	if base != nil {
		c = *base
	}
	prevRedirect := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := validateTargetURL(req.URL.String(), allowInsecure); err != nil {
			return fmt.Errorf("redirect blocked: %w", err)
		}
		if len(via) > 0 && !sameOrigin(req.URL, via[len(via)-1].URL) {
			req.Header.Del("Authorization")
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

// DeliverPending delivers committed outbox entries using default options.
func DeliverPending(
	ctx context.Context,
	txlandBin string,
	dbPath string,
	vault map[string]string,
	client *http.Client,
) (int, error) {
	return DeliverPendingWithOptions(ctx, txlandBin, dbPath, vault, client, DeliverOptions{})
}

func deliverOneEntry(
	ctx context.Context,
	txlandBin string,
	dbPath string,
	entry OutboxEntry,
	vault map[string]string,
	client *http.Client,
	opts DeliverOptions,
) error {
	if err := validateTargetURL(entry.TargetURL, opts.AllowInsecureHTTP); err != nil {
		return fmt.Errorf("outbox id %d: %w", entry.ID, err)
	}
	secret, ok := vault[entry.SecretRef]
	if !ok || secret == "" {
		return fmt.Errorf("missing vault secret for ref %s (outbox id %d)", entry.SecretRef, entry.ID)
	}
	if opts.DryRun {
		plan, _ := json.Marshal(map[string]any{
			"dry_run":         true,
			"id":              entry.ID,
			"idempotency_key": entry.IdempotencyKey,
			"method":          entry.Method,
			"target_url":      entry.TargetURL,
			"secret_ref":      entry.SecretRef,
			"cost":            entry.Cost,
		})
		fmt.Fprintln(opts.Out, string(plan))
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, entry.Method, entry.TargetURL, strings.NewReader(entry.PayloadJSON))
	if err != nil {
		return fmt.Errorf("build request for outbox id %d: %w", entry.ID, err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Idempotency-Key", entry.IdempotencyKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("deliver outbox id %d: %w", entry.ID, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("outbox id %d rejected with HTTP %d", entry.ID, resp.StatusCode)
	}
	mark := exec.CommandContext(
		ctx,
		txlandBin,
		"--db", dbPath,
		"outbox-mark-delivered",
		strconv.FormatInt(entry.ID, 10),
		strconv.Itoa(resp.StatusCode),
	)
	if markOut, err := mark.CombinedOutput(); err != nil {
		return fmt.Errorf("txland outbox-mark-delivered failed for id %d: %w (%s)", entry.ID, err, string(markOut))
	}
	return nil
}

// DeliverPendingWithOptions fetches committed outbox rows from txland, resolves {{SECRET_REF}}
// strictly outside Blood memory, executes HTTP requests with Idempotency-Key (or logs plans in
// DryRun mode without revealing secrets), and marks delivered rows back in txland.
func DeliverPendingWithOptions(
	ctx context.Context,
	txlandBin string,
	dbPath string,
	vault map[string]string,
	client *http.Client,
	opts DeliverOptions,
) (int, error) {
	safeClient := secureHTTPClient(client, opts.AllowInsecureHTTP)
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	cmd := exec.CommandContext(ctx, txlandBin, "--db", dbPath, "outbox-pending")
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("txland outbox-pending failed: %w", err)
	}

	handled := 0
	var errs []error
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 0, initOutboxBufBytes), maxOutboxLineBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry OutboxEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			errs = append(errs, fmt.Errorf("invalid outbox JSON line: %w", err))
			continue
		}
		if err := deliverOneEntry(ctx, txlandBin, dbPath, entry, vault, safeClient, opts); err != nil {
			errs = append(errs, err)
			continue
		}
		handled++
	}
	if err := scanner.Err(); err != nil {
		errs = append(errs, fmt.Errorf("read outbox-pending output: %w", err))
	}
	return handled, errors.Join(errs...)
}

func loadVault(vaultFile string) (map[string]string, error) {
	var raw []byte
	var err error
	if vaultFile != "" {
		raw, err = os.ReadFile(vaultFile)
		if err != nil {
			return nil, fmt.Errorf("read vault file: %w", err)
		}
	} else if env := os.Getenv("TXLAND_VAULT_JSON"); env != "" {
		raw = []byte(env)
	} else {
		return nil, fmt.Errorf("provide --vault PATH or TXLAND_VAULT_JSON")
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse vault JSON: %w", err)
	}
	return m, nil
}

func main() {
	txlandBin := flag.String("txland-bin", "../dist/txland", "path to txland binary")
	dbPath := flag.String("db", "", "path to txland SQLite database")
	vaultFile := flag.String("vault", "", "path to JSON file mapping {{SECRET_REF}} to real secret")
	dryRun := flag.Bool("dry-run", false, "print planned deliveries without sending HTTP requests or mutating status")
	allowInsecureHTTP := flag.Bool("allow-insecure-http", false, "allow plain http:// and private/loopback targets (local demos/tests only)")
	watch := flag.Duration("watch", 0, "poll interval for continuous delivery (e.g. 2s); 0 runs once")
	flag.Parse()

	if *dbPath == "" {
		fmt.Fprintln(os.Stderr, "txland-courier: --db PATH is required")
		os.Exit(2)
	}
	vault, err := loadVault(*vaultFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "txland-courier: %v\n", err)
		os.Exit(2)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	opts := DeliverOptions{DryRun: *dryRun, AllowInsecureHTTP: *allowInsecureHTTP, Out: os.Stdout}

	if *watch <= 0 {
		n, err := DeliverPendingWithOptions(context.Background(), *txlandBin, *dbPath, vault, client, opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "txland-courier: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("{\"delivered\":%d,\"dry_run\":%t}\n", n, *dryRun)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ticker := time.NewTicker(*watch)
	defer ticker.Stop()
	for {
		n, err := DeliverPendingWithOptions(ctx, *txlandBin, *dbPath, vault, client, opts)
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "txland-courier: %v\n", err)
		} else if n > 0 {
			fmt.Printf("{\"delivered\":%d,\"dry_run\":%t}\n", n, *dryRun)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
