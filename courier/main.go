package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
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

// DeliverPending fetches committed outbox rows from txland, resolves {{SECRET_REF}} from
// the external vault strictly outside Blood memory, executes HTTP requests using Go net/http
// with Idempotency-Key, and marks delivered rows back in txland with an audit receipt.
func DeliverPending(
	ctx context.Context,
	txlandBin string,
	dbPath string,
	vault map[string]string,
	client *http.Client,
) (int, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	cmd := exec.CommandContext(ctx, txlandBin, "--db", dbPath, "outbox-pending")
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("txland outbox-pending failed: %w", err)
	}

	delivered := 0
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry OutboxEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return delivered, fmt.Errorf("invalid outbox JSON line: %w", err)
		}
		secret, ok := vault[entry.SecretRef]
		if !ok || secret == "" {
			return delivered, fmt.Errorf("missing vault secret for ref %s (outbox id %d)", entry.SecretRef, entry.ID)
		}
		req, err := http.NewRequestWithContext(ctx, entry.Method, entry.TargetURL, strings.NewReader(entry.PayloadJSON))
		if err != nil {
			return delivered, fmt.Errorf("build request for outbox id %d: %w", entry.ID, err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Idempotency-Key", entry.IdempotencyKey)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return delivered, fmt.Errorf("deliver outbox id %d: %w", entry.ID, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return delivered, fmt.Errorf("outbox id %d rejected with HTTP %d", entry.ID, resp.StatusCode)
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
			return delivered, fmt.Errorf("txland outbox-mark-delivered failed for id %d: %w (%s)", entry.ID, err, string(markOut))
		}
		delivered++
	}
	if err := scanner.Err(); err != nil {
		return delivered, fmt.Errorf("read outbox-pending output: %w", err)
	}
	return delivered, nil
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
	n, err := DeliverPending(context.Background(), *txlandBin, *dbPath, vault, &http.Client{Timeout: 10 * time.Second})
	if err != nil {
		fmt.Fprintf(os.Stderr, "txland-courier: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("{\"delivered\":%d}\n", n)
}
