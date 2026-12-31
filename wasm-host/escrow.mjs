import fs from "node:fs";

/**
 * Zero-dependency wrapper around the formally verified txland BudgetEscrow WASM core
 * (compiled from pure Blood via `pkg/verify` -> `Proof.Proved`).
 */
export class EscrowPolicy {
  constructor(exports, ptr, size = 32) {
    this._e = exports;
    this._ptr = ptr;
    this._size = size;
    this._disposed = false;
  }

  static async load(wasmSource) {
    const bytes =
      wasmSource instanceof Uint8Array
        ? wasmSource
        : fs.readFileSync(wasmSource);
    const { instance } = await WebAssembly.instantiate(bytes, {});
    const e = instance.exports;
    if (typeof e.__wasm_call_ctors === "function") {
      e.__wasm_call_ctors();
    }
    const ptr = e.blood_alloc(32, 16) >>> 0;
    if (ptr === 0) {
      throw new Error("txland escrow_core.wasm: blood_alloc returned NULL");
    }
    return new EscrowPolicy(e, ptr, 32);
  }

  _assertAlive() {
    if (this._disposed) {
      throw new Error("EscrowPolicy instance has been disposed");
    }
  }

  init(totalBudget) {
    this._assertAlive();
    return this._e.txland_escrow_init(this._ptr, totalBudget) === 1;
  }

  fork(branchId, secretRef) {
    this._assertAlive();
    return this._e.txland_escrow_fork(this._ptr, branchId, secretRef) === 1;
  }

  reserve(branchId, amount) {
    this._assertAlive();
    return this._e.txland_escrow_reserve(this._ptr, branchId, amount) === 1;
  }

  stageOutbox(branchId) {
    this._assertAlive();
    return this._e.txland_escrow_stage_outbox(this._ptr, branchId) === 1;
  }

  canCommit(branchId) {
    this._assertAlive();
    return this._e.txland_escrow_can_commit(this._ptr, branchId) === 1;
  }

  commit(branchId) {
    this._assertAlive();
    return this._e.txland_escrow_commit(this._ptr, branchId) === 1;
  }

  rollback(branchId) {
    this._assertAlive();
    return this._e.txland_escrow_rollback(this._ptr, branchId) === 1;
  }

  advanceEpoch() {
    this._assertAlive();
    return this._e.txland_escrow_advance_epoch(this._ptr) === 1;
  }

  dispose() {
    if (!this._disposed) {
      this._e.blood_free(this._ptr, this._size);
      this._disposed = true;
    }
  }

  [Symbol.dispose]() {
    this.dispose();
  }
}
