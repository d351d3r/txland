package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type capturedReq struct {
	Method         string
	Path           string
	Auth           string
	IdempotencyKey string
	Body           string
}

func runMCPSession(t *testing.T, txlandBin, dbPath string, lines []string) []string {
	t.Helper()
	cmd := exec.Command(txlandBin, "--db", dbPath, "--budget", "100")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("txland MCP session failed: %v\nstderr: %s\nstdout: %s", err, stderr.String(), stdout.String())
	}
	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func TestCourierDeliversWithZeroSecretInDB(t *testing.T) {
	const realSecret = "sk_live_REAL_SECRET_9999"
	const secretRef = "{{SECRET_STRIPE_LIVE}}"
	const idemKey = "courier-idem-1"
	const payload = `{"amount":4200,"currency":"usd"}`

	var mu sync.Mutex
	var got []capturedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, capturedReq{
			Method:         r.Method,
			Path:           r.URL.Path,
			Auth:           r.Header.Get("Authorization"),
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
			Body:           string(body),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	txlandBin := filepath.Clean("../dist/txland")
	dbPath := filepath.Join(t.TempDir(), "txland.db")

	stageArgs, _ := json.Marshal(map[string]any{
		"branch_id":       1,
		"idempotency_key": idemKey,
		"method":          "POST",
		"target_url":      srv.URL + "/charge",
		"secret_ref":      secretRef,
		"payload_json":    payload,
		"cost":            25,
	})

	runMCPSession(t, txlandBin, dbPath, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"courier-test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"txland_fork","arguments":{"name":"pay-agent","secret_ref":"` + secretRef + `"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"txland_kv_set","arguments":{"branch_id":1,"key":"charge:1","value":"pending"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"txland_stage_outbox","arguments":` + string(stageArgs) + `}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"txland_commit","arguments":{"branch_id":1}}}`,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	vault := map[string]string{secretRef: realSecret}

	n, err := DeliverPendingWithOptions(ctx, txlandBin, dbPath, vault, srv.Client(), DeliverOptions{AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("DeliverPending failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 delivered, got %d", n)
	}

	mu.Lock()
	if len(got) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 HTTP request, got %d", len(got))
	}
	req := got[0]
	mu.Unlock()
	if req.Method != "POST" || req.Path != "/charge" {
		t.Fatalf("unexpected method/path: %s %s", req.Method, req.Path)
	}
	if req.Auth != "Bearer "+realSecret {
		t.Fatalf("unexpected Authorization header: %q", req.Auth)
	}
	if req.IdempotencyKey != idemKey {
		t.Fatalf("unexpected Idempotency-Key: %q", req.IdempotencyKey)
	}
	if req.Body != payload {
		t.Fatalf("unexpected body: %q", req.Body)
	}

	// Re-running DeliverPending must be idempotent (0 duplicate HTTP calls).
	n2, err := DeliverPendingWithOptions(ctx, txlandBin, dbPath, vault, srv.Client(), DeliverOptions{AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("second DeliverPending failed: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("expected 0 delivered on rerun, got %d", n2)
	}
	mu.Lock()
	totalReqs := len(got)
	mu.Unlock()
	if totalReqs != 1 {
		t.Fatalf("expected exactly 1 total HTTP request, got %d", totalReqs)
	}

	// Verify RFC 8785 JCS audit chain contains fork + commit + deliver:200.
	replies := runMCPSession(t, txlandBin, dbPath, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"courier-test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"txland_audit_verify","arguments":{}}}`,
	})
	if len(replies) < 2 || !strings.Contains(replies[1], `\"valid\":true`) || !strings.Contains(replies[1], `\"count\":3`) {
		t.Fatalf("audit verify failed: %v", replies)
	}

	// Zero-secret boundary proof: raw secret bytes must NEVER appear in the SQLite DB file on disk.
	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db file: %v", err)
	}
	if bytes.Contains(dbBytes, []byte(realSecret)) {
		t.Fatalf("SECURITY VIOLATION: raw secret found in SQLite DB file!")
	}
}

func TestCourierDryRunSendsZeroHTTPRequests(t *testing.T) {
	const realSecret = "sk_live_DRY_RUN_SECRET"
	const secretRef = "{{SECRET_DRY}}"

	hit := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	txlandBin := filepath.Clean("../dist/txland")
	dbPath := filepath.Join(t.TempDir(), "dryrun.db")

	stageArgs, _ := json.Marshal(map[string]any{
		"branch_id":       1,
		"idempotency_key": "dry-idem-1",
		"method":          "POST",
		"target_url":      srv.URL + "/dry",
		"secret_ref":      secretRef,
		"payload_json":    `{"x":1}`,
		"cost":            10,
	})
	runMCPSession(t, txlandBin, dbPath, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"dry-test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"txland_fork","arguments":{"name":"dry-agent","secret_ref":"` + secretRef + `"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"txland_stage_outbox","arguments":` + string(stageArgs) + `}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"txland_commit","arguments":{"branch_id":1}}}`,
	})

	var buf bytes.Buffer
	n, err := DeliverPendingWithOptions(
		context.Background(),
		txlandBin,
		dbPath,
		map[string]string{secretRef: realSecret},
		srv.Client(),
		DeliverOptions{DryRun: true, AllowInsecureHTTP: true, Out: &buf},
	)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if n != 1 || hit != 0 {
		t.Fatalf("expected n=1 hit=0, got n=%d hit=%d", n, hit)
	}
	if strings.Contains(buf.String(), realSecret) {
		t.Fatalf("dry-run leaked secret into output!")
	}
	if !strings.Contains(buf.String(), secretRef) {
		t.Fatalf("expected secret_ref in dry-run plan: %s", buf.String())
	}
}

func TestValidateTargetURLBlocksInsecureAndSSRF(t *testing.T) {
	blocked := []string{
		"http://example.com/hook",
		"http://169.254.169.254/latest/meta-data",
		"https://169.254.169.254/latest/meta-data",
		"https://127.0.0.1/internal",
		"https://10.0.0.1/internal",
		"https://172.16.0.5/internal",
		"https://192.168.1.1/internal",
		"https://localhost/admin",
		"https://[::1]/admin",
		"file:///etc/passwd",
	}
	for _, raw := range blocked {
		if err := validateTargetURL(raw, false); err == nil {
			t.Errorf("expected validateTargetURL(%q, false) to fail", raw)
		}
	}
	if err := validateTargetURL("https://api.stripe.com/v1/charges", false); err != nil {
		t.Errorf("expected public https URL to pass: %v", err)
	}
}

func TestRedirectStripsAuthorizationCrossOrigin(t *testing.T) {
	var seenAuth string
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/final", http.StatusTemporaryRedirect)
	}))
	defer src.Close()

	client := secureHTTPClient(src.Client(), true)
	req, _ := http.NewRequest(http.MethodPost, src.URL+"/start", nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("redirect failed: %v", err)
	}
	_ = resp.Body.Close()
	if seenAuth != "" {
		t.Fatalf("SECURITY VIOLATION: Authorization leaked across redirect: %q", seenAuth)
	}
}

func TestCourierLargePayloadAndNoHOLBlocking(t *testing.T) {
	var delivered int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	txlandBin := filepath.Clean("../dist/txland")
	dbPath := filepath.Join(t.TempDir(), "nohol.db")
	largeVal := strings.Repeat("x", 90*1024)
	stageMissing, _ := json.Marshal(map[string]any{
		"branch_id":       1,
		"idempotency_key": "miss-1",
		"method":          "POST",
		"target_url":      srv.URL + "/miss",
		"secret_ref":      "{{MISSING_REF}}",
		"payload_json":    `{"ok":false}`,
		"cost":            10,
	})
	stageBig, _ := json.Marshal(map[string]any{
		"branch_id":       2,
		"idempotency_key": "big-1",
		"method":          "POST",
		"target_url":      srv.URL + "/big",
		"secret_ref":      "{{GOOD_REF}}",
		"payload_json":    `{"blob":"` + largeVal + `"}`,
		"cost":            10,
	})
	runMCPSession(t, txlandBin, dbPath, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"nohol-test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"txland_fork","arguments":{"name":"miss-agent","secret_ref":"{{MISSING_REF}}"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"txland_stage_outbox","arguments":` + string(stageMissing) + `}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"txland_commit","arguments":{"branch_id":1}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"txland_fork","arguments":{"name":"big-agent","secret_ref":"{{GOOD_REF}}"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"txland_stage_outbox","arguments":` + string(stageBig) + `}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"txland_commit","arguments":{"branch_id":2}}}`,
	})

	n, err := DeliverPendingWithOptions(
		context.Background(),
		txlandBin,
		dbPath,
		map[string]string{"{{GOOD_REF}}": "secret-good"},
		srv.Client(),
		DeliverOptions{AllowInsecureHTTP: true},
	)
	if err == nil {
		t.Fatalf("expected error for missing secret entry")
	}
	if n != 1 || delivered != 1 {
		t.Fatalf("expected second large entry to deliver despite first failing: n=%d delivered=%d err=%v", n, delivered, err)
	}
}
