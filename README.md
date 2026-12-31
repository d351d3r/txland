# txland

**`git branch` + `diff` + `commit` for AI agent database mutations and external API calls.**

> Git and `Ataraxy/land` let agents safely edit code in branches and merge only what passes review. `txland` brings that exact same safety net to databases and HTTP APIs.

---

## The Problem

Most teams keep AI agents stuck in **read-only chat mode** because the moment an agent can mutate a database or call an external API (payments, CRM, Jira, email, cloud), four things break immediately:

1. **You can't undo the outside world.** If an agent fails on step 8 of 10, the `POST` it sent on step 3 and the row it overwrote in SQL are already live. Unlike code, there is no `git branch` or `git reset` for databases and SaaS APIs.
2. **Per-call approval kills autonomy.** Existing MCP proxies ask a human to click "Allow" on *every single tool call*. On a 20-step task, humans become rubber-stamp buttons — or turn the checks off.
3. **API keys sit inside the agent's environment.** To call Stripe, GitHub, or a CRM, agents are handed real tokens. A single prompt injection from an email, ticket, or web page can exfiltrate them.
4. **Agent swarms overspend and overwrite each other.** Three parallel agents read the same `$100` budget and the same row: two spend `$60` each (`$120 > $100`), or the slower agent silently clobbers the faster agent's update.

---

## Without `txland` vs. With `txland`

| Scenario | Without `txland` | With `txland` |
|---|---|---|
| Agent fails halfway through a multi-step task | Partial DB writes and live HTTP `POST`s left in production | `rollback` discards the entire branch with zero side effects |
| Reviewing agent actions | Click "Approve" 20–30 times per task | Review one unified **3-way diff** and click `commit` (`land`) once |
| Prompt injection tries to steal API keys | Real token leaked from agent memory/env | Agent only sees surrogate labels like `{{SECRET_STRIPE}}` |
| 3 parallel agents share a `$100` budget | Race conditions cause overspend or silent overwrites | Shared `BudgetEscrow` reserves spend; stale commits are rejected (`NoStaleAdmit`) |

---

## How It Works (30-Second Walkthrough)

Three agents share a **`$100` budget** and connect to `txland` over standard MCP:

1. **Branch A** forks, stages `account:1 = "bal=40"`, and queues a `$60` charge with `secret_ref: "{{SECRET_STRIPE_A}}"`. Remaining budget: `$40`.
2. **Branch B** forks from the same version, stages `account:1 = "bal=60"`, and queues a `$40` charge. Remaining budget: `$0`.
3. **Branch C** tries to queue a `$10` charge → **rejected immediately** (`BudgetExceeded`).
4. **Branch A** commits (`land`). `main` advances from version `0` to `1` (`$60` committed).
5. **Branch B** inspects its diff → sees `conflict: true` on `account:1`. Trying to commit is **rejected** (`StaleBranch` / `NoStaleAdmit`). Branch B rolls back, freeing its `$40` reserve.
6. **Branch C** retries its `$10` charge and commits cleanly (`$70` total committed, `$30` remaining).
7. The external Go **`txland-courier`** resolves `{{SECRET_STRIPE_A}}` and `{{SECRET_STRIPE_C}}` from your Vault *outside* `txland`, injects `Authorization: Bearer ...` + `Idempotency-Key` on the wire, delivers the 2 HTTP requests, and records `deliver:200` receipts. **Zero raw secret bytes ever enter SQLite.**

Run this exact scenario locally with one command: `make demo`.

---

## Architecture

```mermaid
flowchart LR
    A[AI Agents / Swarm] -->|MCP JSON-RPC stdio| G[txland Gateway\nBlood 0.0.29]
    G -->|read-your-writes + OCC| DB[(SQLite MVCC\nbranch_writes / branch_reads)]
    G -->|pure policy check| W[escrow_core.wasm\nProved BudgetEscrow]
    G -->|append-only| AU[(RFC 8785 JCS +\nSHA-256 Audit Chain)]
    DB -->|committed outbox\nsecret_ref only| C[txland-courier\nGo 1.27.5]
    V[(External Vault)] -->|inject token on wire| C
    C -->|HTTPS + Idempotency-Key| EXT[External APIs / SaaS]
    C -->|mark-delivered + receipt| G
```

### How It's Guaranteed Under the Hood

1. **Formal Safety (`Proof.Proved`):** `escrow_core.blood` is zero-I/O, zero-string, and exhaustively model-checked by Blood `pkg/verify` (`1,179` states, `2,566` edges, max depth `10`):
   - **Budget conservation:** `committed_total + reserved_total <= total_budget`
   - **Single finality:** no double commit or double rollback
   - **`NoStaleAdmit` (OCC/CAS):** commit requires `base_version == main_version` and `lease_epoch == current_epoch`
   - **Outbox consistency:** staged outbox count never exceeds reserved budget
2. **Zero-Secret Staging Boundary:** Staging tables only accept surrogate descriptors (`{{SECRET_REF}}`). Raw API tokens are rejected on ingress and injected strictly by the external Go `1.27.5` `txland-courier` process at delivery time.
3. **Hardened Protocol Input:** All untrusted MCP JSON-RPC tool arguments are parsed into SipHash-keyed `std.SecureMap<str, str>` (never unseeded hash maps).
4. **Tamper-Evident Audit Trail:** Every `fork`, `commit`, `rollback`, and `deliver:<status>` event emits an **RFC 8785 (JCS)** canonical JSON receipt chained via **SHA-256**.
5. **Portable Policy Core:** `escrow_core.wasm` (`\0asm` v1, **5.7 KiB raw / 2.5 KiB gzip**) exports all 8 policy transitions with a zero-dependency Node wrapper (`wasm-host/escrow.mjs`).

---

## Quick Start

### Prerequisites

- [Blood `0.0.29`](https://github.com/anomalyco/blood) (pinned in `.blood-version`)
- `lld` / `wasm-ld` (LLVM `20.1.8+`)
- Go `1.27.5+` (for `txland-courier`)
- Node `24+` (for WASM host SDK tests)

### Build, Test, and Demo

```sh
make build   # builds dist/txland, dist/escrow_core.wasm, dist/txland-courier
make test    # blood lint (0 findings), blood check, blood test, Node WASM tests, Go race tests
make demo    # runs 3-agent swarm conflict + rollback + courier delivery + zero-secret DB proof
```

### MCP Client Configuration

Add `txland` to OpenCode, Claude Code, or any MCP-compatible client:

```json
{
  "mcpServers": {
    "txland": {
      "command": "/path/to/txland/dist/txland",
      "args": ["--db", "/path/to/txland.db", "--budget", "100"]
    }
  }
}
```

---

## MCP Tools (12)

| Tool | Purpose |
|---|---|
| `txland_status` | Global budget escrow, `main_version`, `current_epoch`, open branches, pending outbox, and audit validity |
| `txland_list_branches` | List all branches with phase, version, epoch, reserve, and surrogate `secret_ref` |
| `txland_fork` | Fork an isolated MVCC staging branch bound to `{{SECRET_REF}}` |
| `txland_kv_get` | Read a key inside a branch (read-your-writes + OCC read-set tracking) |
| `txland_kv_set` | Stage a KV write without mutating `main` |
| `txland_kv_delete` | Stage a KV delete without mutating `main` |
| `txland_stage_outbox` | Stage a Credential-Free external HTTP action with `BudgetEscrow` reserve |
| `txland_diff` | Compute 3-way KV diff, staged outbox count, reserve, and OCC/epoch conflict flags |
| `txland_commit` | Atomically land a conflict-free branch into `main` and append a JCS+SHA-256 receipt |
| `txland_rollback` | Discard staged writes, release reserved budget, and append a receipt |
| `txland_advance_epoch` | Rotate global lease epoch, invalidating stale open branches (`NoStaleAdmit`) |
| `txland_audit_verify` | Verify the entire RFC 8785 JCS + SHA-256 audit receipt hash chain |

---

## CLI Reference

```text
txland [--db PATH] [--budget N] [command]

commands:
  serve                               Run MCP JSON-RPC server over stdio (default)
  status                              Print global budget, epoch, and audit summary
  branches                            List all staging branches
  diff <branch_id>                    Print 3-way diff for a branch
  commit <branch_id>                  Atomically land a conflict-free branch
  rollback <branch_id>                Roll back a branch and release reserved budget
  audit-verify                        Verify RFC 8785 JCS + SHA-256 receipt chain
  outbox-pending                      Emit committed outbox rows as NDJSON
  outbox-mark-delivered <id> <status> Mark outbox entry delivered with audit receipt
  --version, -V                       Print version
  --help, -h                          Print help
```

### External Outbox Courier (`txland-courier`)

```sh
TXLAND_VAULT_JSON='{"{{SECRET_STRIPE}}":"sk_live_..."}' \
  ./dist/txland-courier --txland-bin ./dist/txland --db /path/to/txland.db --dry-run

TXLAND_VAULT_JSON='{"{{SECRET_STRIPE}}":"sk_live_..."}' \
  ./dist/txland-courier --txland-bin ./dist/txland --db /path/to/txland.db --watch 2s
```

---

## Portable WASM Policy SDK

```js
import { EscrowPolicy } from "./wasm-host/escrow.mjs";

const policy = await EscrowPolicy.load("./dist/escrow_core.wasm");
try {
  policy.init(2);
  policy.fork(0, 11);
  policy.fork(1, 22);
  policy.reserve(0, 1);
  policy.reserve(1, 1);
  policy.commit(0);   // true
  policy.commit(1);   // false (NoStaleAdmit)
  policy.rollback(1); // true
} finally {
  policy.dispose();
}
```

---

## Repository Layout

```text
escrow_core.blood         Pure finite-state BudgetEscrow + Outbox core & WASM C-ABI exports
escrow_core_tests.blood   Exhaustive pkg/verify model-checking proof (Proof.Proved)
audit_jcs.blood           RFC 8785 (JCS) canonicalizer + SHA-256 hash-chain receipts
branch_store.blood        SQLite MVCC staging, 3-way diff, OCC, BudgetEscrow, Outbox
mcp_gateway.blood         12-tool MCP gateway using std.SecureMap for untrusted input
main.blood                Operator CLI & NDJSON MCP stdio server
gateway_tests.blood       Swarm conflict, zero-secret, epoch, delivery, and MCP tests
storage_smoke_tests.blood Compile-time provide smoke tests (mcp, sql.sqlite.Memory, SecureMap)
wasm-host/                Zero-dependency EscrowPolicy JS wrapper & tests
courier/                  External Go 1.27.5 Outbox Courier (--dry-run, --watch, tests)
examples/swarm-demo.sh    End-to-end 3-agent swarm + courier + zero-secret DB demo
.github/workflows/ci.yml  GitHub Actions CI (Blood 0.0.29, lld, Node 24, Go 1.27.5)
```

---

## Security Model & Boundaries

- **Pre-alpha compiler caution:** Live TLS and secret handling are intentionally kept outside Blood in the Go `1.27.5` `txland-courier` (or via `crypto.awslc` + `tls.awslc` if extended in-process). Never run live tokens in `--dev` builds.
- **No dynamic effect handlers:** Blood resolves `needs`/`provide` statically at compile time. Tests swap providers (`sql.sqlite.Memory`, `std.sys.Clock.Fixed`, `std.sys.Random.Fixed`) at build time; runtime branch isolation is enforced explicitly in SQLite via `branch_id`.

## License

[Apache-2.0](LICENSE)
