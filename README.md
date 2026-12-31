# txland

**Transactional Execution Finality & MVCC Staging Gateway for AI Agents.**

> Git and `Ataraxy/land` atomically land code branches. `txland` atomically lands database mutations and external API calls.

`txland` sits between autonomous AI agents (via standard **MCP**) and the outside world. Agents work freely inside isolated staging branches with **zero raw credentials in memory**, reserve spend from a shared swarm **`BudgetEscrow`**, inspect a unified **3-way diff**, and commit atomically (`land`) — or roll back without leaving a single side effect.

The `BudgetEscrow` state machine is written in pure [Blood](https://github.com/anomalyco/blood), exhaustively model-checked via `pkg/verify` (**`Proof.Proved`** across 1,179 reachable states), and compiled to a **2.5 KiB gzipped WebAssembly module** embeddable in any Go, Rust, or Node host.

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

### Core Guarantees

1. **Formal Safety (`Proof.Proved`):** `escrow_core.blood` is zero-I/O, zero-string, and exhaustively checked by Blood `pkg/verify` (`1,179` states, `2,566` edges, max depth `10`):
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
