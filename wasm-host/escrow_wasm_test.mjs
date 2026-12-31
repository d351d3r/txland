import assert from "node:assert/strict";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { EscrowPolicy } from "./escrow.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const wasmPath = path.resolve(here, "../dist/escrow_core.wasm");

test("EscrowPolicy enforces budget conservation, single finality, and NoStaleAdmit", async () => {
  const policy = await EscrowPolicy.load(wasmPath);
  try {
    assert.equal(policy.init(2), true);
    assert.equal(policy.fork(0, 11), true);
    assert.equal(policy.fork(1, 22), true);

    assert.equal(policy.reserve(0, 1), true);
    assert.equal(policy.reserve(1, 1), true);
    assert.equal(policy.reserve(0, 1), false);

    assert.equal(policy.stageOutbox(0), true);
    assert.equal(policy.canCommit(0), true);
    assert.equal(policy.commit(0), true);

    // Single finality: double commit refused.
    assert.equal(policy.commit(0), false);

    // NoStaleAdmit: stale branch refused after main_version advanced.
    assert.equal(policy.canCommit(1), false);
    assert.equal(policy.commit(1), false);

    assert.equal(policy.rollback(1), true);
    assert.equal(policy.rollback(1), false);
  } finally {
    policy.dispose();
  }
});

test("EscrowPolicy rejects commit after lease epoch advance", async () => {
  const policy = await EscrowPolicy.load(wasmPath);
  try {
    assert.equal(policy.init(2), true);
    assert.equal(policy.fork(0, 7), true);
    assert.equal(policy.reserve(0, 1), true);
    assert.equal(policy.advanceEpoch(), true);
    assert.equal(policy.canCommit(0), false);
    assert.equal(policy.commit(0), false);
  } finally {
    policy.dispose();
  }
});
