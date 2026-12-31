import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const wasmPath = path.resolve(here, "../dist/escrow_core.wasm");

async function loadEscrow() {
  const bytes = fs.readFileSync(wasmPath);
  const { instance } = await WebAssembly.instantiate(bytes, {});
  const e = instance.exports;
  if (typeof e.__wasm_call_ctors === "function") {
    e.__wasm_call_ctors();
  }
  return e;
}

test("escrow_core.wasm enforces budget conservation, single finality, and NoStaleAdmit", async () => {
  const e = await loadEscrow();
  const ptr = e.blood_alloc(32, 16) >>> 0;
  assert.ok(ptr !== 0, "blood_alloc returned non-null");
  try {
    assert.equal(e.txland_escrow_init(ptr, 2), 1);
    assert.equal(e.txland_escrow_fork(ptr, 0, 11), 1);
    assert.equal(e.txland_escrow_fork(ptr, 1, 22), 1);

    // Budget is 2: branch 0 reserves 1, branch 1 reserves 1, extra reserve refused.
    assert.equal(e.txland_escrow_reserve(ptr, 0, 1), 1);
    assert.equal(e.txland_escrow_reserve(ptr, 1, 1), 1);
    assert.equal(e.txland_escrow_reserve(ptr, 0, 1), 0);

    // Stage outbox item on branch 0 and commit.
    assert.equal(e.txland_escrow_stage_outbox(ptr, 0), 1);
    assert.equal(e.txland_escrow_can_commit(ptr, 0), 1);
    assert.equal(e.txland_escrow_commit(ptr, 0), 1);

    // Single finality: double commit refused.
    assert.equal(e.txland_escrow_commit(ptr, 0), 0);

    // NoStaleAdmit: branch 1 base_version is stale after branch 0 committed.
    assert.equal(e.txland_escrow_can_commit(ptr, 1), 0);
    assert.equal(e.txland_escrow_commit(ptr, 1), 0);

    // Rollback cleanly closes branch 1.
    assert.equal(e.txland_escrow_rollback(ptr, 1), 1);
    assert.equal(e.txland_escrow_rollback(ptr, 1), 0);
  } finally {
    e.blood_free(ptr, 32);
  }
});

test("escrow_core.wasm rejects commit after lease epoch advance", async () => {
  const e = await loadEscrow();
  const ptr = e.blood_alloc(32, 16) >>> 0;
  assert.ok(ptr !== 0);
  try {
    assert.equal(e.txland_escrow_init(ptr, 2), 1);
    assert.equal(e.txland_escrow_fork(ptr, 0, 7), 1);
    assert.equal(e.txland_escrow_reserve(ptr, 0, 1), 1);
    assert.equal(e.txland_escrow_advance_epoch(ptr), 1);
    assert.equal(e.txland_escrow_can_commit(ptr, 0), 0);
    assert.equal(e.txland_escrow_commit(ptr, 0), 0);
  } finally {
    e.blood_free(ptr, 32);
  }
});
