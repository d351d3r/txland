# txland

Transactional **Execution Finality & MVCC Staging Gateway** for AI agents — built on [Blood](https://github.com/anomalyco/blood) with a formally checked `BudgetEscrow` core (`pkg/verify` -> `Proved`) compiled to portable `wasm32`.

> `Ataraxy/land` lands Git branches; `txland` atomically lands database and external API branches.

## Pinned Toolchain

- Canonical repo: `https://github.com/d351d3r/txland` (submodule `projects/txland` inside `life-os`).
- Primary environment: VPS (`linux-x86_64`, `~/projects/life-os/projects/txland`).
- Blood: `0.0.29` (VPS `#60aab0c7`, store vintage `#0a10e4f8`), LLVM/LLD `20.1.8` (`clang`, `wasm-ld`) — see `.blood-version`.

## Architectural Contract (Day 1)

1. **Compile-time `needs` / `provide` for deterministic tests:**
   Blood resolves `needs` / `provide` statically at compile time. Tests swap external I/O for in-memory providers (`std.sys.MemFs`, `sql.sqlite` memory DB, deterministic clocks); runtime branch isolation uses an explicit `branch_id -> BranchSandbox` map inside `BranchStore`.
2. **Pure verifiable core (`escrow_core.blood`):**
   Zero I/O, zero strings, zero system `needs`, small finite integer domain. Verified exhaustively by `pkg/verify` (`Proof.Proved` — never `Bounded`/`Sampled`) over 4 invariants:
   - Budget conservation: `committed_total + reserved_total <= total_budget`.
   - Single finality / no double commit or double rollback.
   - `NoStaleAdmit` (OCC/CAS): commit allowed only if `base_version == main_version` and `lease_epoch == current_epoch`.
   - Outbox/budget consistency and surrogate `SecretRef` IDs (no raw secrets in staging).
3. **Portable WASM policy engine:**
   `escrow_core` compiles directly to `wasm32-unknown-unknown` (`--emit cdylib`) with zero host `needs`, allowing embedding inside production Go/Rust gateways.
4. **Pre-alpha security hygiene for live `land`:**
   - Untrusted MCP/HTTP JSON arguments parsed strictly into `std.SecureMap` (never unseeded `std.Map`).
   - Live TLS/crypto must use `crypto.awslc` + `tls.awslc` (or an external courier process), never unaudited `pkg/tls` or `--dev` builds with live tokens.
   - Audit receipts canonicalized via **RFC 8785 (JCS) + SHA-256**.

## Day 1 Verification (2027-01-01)

- `blood lint`: `0 lint findings`
- `blood check`: `ok: check`
- `blood test`: `6/6 passed` (`0 failed`, `0 refused`)
  - `escrow model proved exhaustively`: **`Proof.Proved`** (**1,179 states**, **2,566 edges**, **max depth 10**)
  - `escrow rejects stale commit (NoStaleAdmit)`: passed
  - `mcp catalog and line framer smoke`: passed
  - `sqlite memory outbox staging with compile-time provide`: passed
  - `untrusted mcp args stored in SecureMap`: passed
- WASM build:
  ```sh
  blood build txland.wasm_escrow_commit --target wasm32-unknown-unknown --emit cdylib --release --opt z -o dist/escrow_core.wasm
  ```
  - Magic: `\0asm` v1, **5,741 bytes raw**, **2,505 bytes gzip (level 9)** on VPS Linux x86_64 (macOS arm64: 5,667 B / 2,529 B)
  - Exports: `txland_escrow_{init,fork,reserve,stage_outbox,commit,rollback,advance_epoch,can_commit}` (+ `memory`, `__wasm_call_ctors`, `blood_alloc`, `blood_free`, `__blood_last_trap_ptr`)
- Official Blood registry confirmed: `crypto.awslc` and `tls.awslc` available for audited TLS/crypto on live `land`.

## Layout

- `escrow_core.blood` — pure finite-state `BudgetEscrow` + `Outbox` state machine with `@export` WASM ABI.
- `escrow_core_tests.blood` — exhaustive `pkg/verify` model-checking test asserting `Proved`.
- `host_smoke_tests.blood` — compile-time integration smoke test for `pkg/mcp`, `sql.sqlite`, and `std.SecureMap`.
- `main.blood` — minimal CLI entry point.

## Day 2 Verification (2027-01-01, VPS `linux-x86_64`)

- New modules:
  - `audit_jcs.blood` — canonical **RFC 8785 (JCS)** JSON serializer + `SHA-256` hash-chain receipts and `verify_receipt_chain`.
  - `branch_store.blood` — SQLite-backed MVCC staging store with read-your-writes delta tables (`branch_writes`), OCC read-set tracking (`branch_reads`), 3-way diff, `NoStaleAdmit` (version + lease epoch), shared `BudgetEscrow`, Credential-Free Outbox (`{{SECRET_REF}}` enforced), and chained audit receipts.
  - `mcp_gateway.blood` — 9 standard MCP tools over `mcp.Session` with untrusted arguments parsed strictly into `std.SecureMap<str, str>`.
  - `main.blood` — native NDJSON MCP stdio server (`--budget N`, optional `--db PATH` for persistent SQLite, default in-memory).
  - `day2_tests.blood` — 3-agent swarm budget/conflict/rollback/tamper test, zero-secret boundary test, epoch expiration test, and full MCP JSON-RPC session test.
- Checks:
  - `blood check`: `ok: check`
  - `blood test`: `10/10 passed` (`0 failed`, `0 refused`, including `Proof.Proved` 1,179 states / 2,566 edges / depth 10)
  - `blood build --release -o dist/txland`: **6.6 MiB** native binary, verified live over stdio JSON-RPC (`initialize` -> `tools/list` [9 tools] -> `txland_fork` -> `txland_audit_verify`)
  - `dist/escrow_core.wasm`: intact (`\0asm` v1, **5,741 B raw / 2,505 B gzip**, 8 `txland_escrow_*` exports)

### MCP Tools

`txland_fork`, `txland_kv_get`, `txland_kv_set`, `txland_kv_delete`, `txland_stage_outbox`, `txland_diff`, `txland_commit`, `txland_rollback`, `txland_audit_verify`.

### Run (on VPS)

```sh
./dist/txland --budget 100                 # in-memory SQLite
./dist/txland --db /path/to.db --budget 100 # persistent SQLite
```

## Day 3 Verification (2027-01-01, VPS `linux-x86_64`)

- **Zero lint findings:** `blood lint` -> `ok: 0 lint findings` (`OutboxSpec`, explicit error handling, `@derive(Copy)` on `CliCmd`, `txland_advance_epoch` wired as the 10th MCP tool, dead template removed).
- **Outbox delivery CLI:**
  - `./dist/txland --db <path> outbox-pending` — emits committed Credential-Free Outbox rows as JSON lines.
  - `./dist/txland --db <path> outbox-mark-delivered <id> <http_status>` — marks delivery and appends an RFC 8785 JCS + `SHA-256` `deliver:<status>` audit receipt.
- **Node 24 WASM host harness** (`wasm-host/escrow_wasm_test.mjs`):
  - `node --test wasm-host/escrow_wasm_test.mjs` -> **`2/2 pass`** (budget conservation, single finality, `NoStaleAdmit`, epoch expiration against `dist/escrow_core.wasm`).
- **Go 1.27.5 Outbox Courier** (`courier/`):
  - Resolves `{{SECRET_REF}}` strictly outside Blood memory, executes HTTP with `Authorization: Bearer` + `Idempotency-Key`, and marks delivery back in `txland`.
  - `cd courier && go test -v ./...` -> **`PASS`** (proves exact delivery, idempotent rerun with 0 duplicates, `audit_verify` `valid:true count:3`, and **0 raw secret bytes** anywhere in the SQLite DB file).
- **Suite:** `blood check` (`ok`), `blood test` (`10/10 passed`, `Proof.Proved` intact).

### MCP Tools (10)

`txland_fork`, `txland_kv_get`, `txland_kv_set`, `txland_kv_delete`, `txland_stage_outbox`, `txland_diff`, `txland_commit`, `txland_rollback`, `txland_advance_epoch`, `txland_audit_verify`.
