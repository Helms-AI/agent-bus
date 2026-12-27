import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { BusError } from './errors.mjs';
import { ensureDir, readJson } from './util.mjs';

export const SPEND_STATE_CLAIMED = 'claimed';
export const SPEND_STATE_SPENT = 'spent';

function tokenHash(tokenId) {
  return crypto.createHash('sha256').update(String(tokenId)).digest('hex');
}

function validateArgs(tokenId, claimant) {
  if (typeof tokenId !== 'string' || tokenId.trim() === '') {
    throw new BusError('bad_id', 'spend tokenId must not be empty');
  }
  if (typeof claimant !== 'string' || claimant.trim() === '') {
    throw new BusError('bad_agent', 'spend claimant must not be empty');
  }
}

/**
 * POSIX O_EXCL two-phase atomic spend store (unused -> claimed -> spent).
 * Under N concurrent claimOnce() calls for the same tokenId, strictly 1 succeeds
 * and N-1 fail deterministically with `already_spent`.
 */
export class FileSpendStore {
  constructor(dir, now = () => new Date()) {
    this.dir = dir;
    this.now = now;
  }

  _claimPath(tokenId) {
    return path.join(this.dir, `${tokenHash(tokenId)}.claim`);
  }

  _spentPath(tokenId) {
    return path.join(this.dir, `${tokenHash(tokenId)}.spent`);
  }

  _writeExclusive(filePath, payload) {
    ensureDir(this.dir);
    let fd;
    try {
      fd = fs.openSync(filePath, fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL, 0o600);
    } catch (err) {
      if (err.code === 'EEXIST') {
        throw new BusError('already_spent', 'this one-time token has already been claimed or spent');
      }
      throw err;
    }
    try {
      fs.writeFileSync(fd, payload, 'utf8');
      fs.fsyncSync(fd);
    } catch (err) {
      try { fs.rmSync(filePath, { force: true }); } catch {}
      throw err;
    } finally {
      fs.closeSync(fd);
    }
  }

  claimOnce(tokenId, claimant) {
    validateArgs(tokenId, claimant);
    const spentPath = this._spentPath(tokenId);
    if (fs.existsSync(spentPath)) {
      throw new BusError('already_spent', 'this one-time token has already been spent');
    }
    const now = this.now();
    const claimId = crypto.randomBytes(16).toString('hex');
    const claim = {
      token_id: tokenId,
      claim_id: claimId,
      claimed_by: claimant,
      claimed_at: now.toISOString(),
      state: SPEND_STATE_CLAIMED,
      revision: 1,
    };
    const claimPath = this._claimPath(tokenId);
    this._writeExclusive(claimPath, `${JSON.stringify(claim)}\n`);
    if (fs.existsSync(spentPath)) {
      fs.rmSync(claimPath, { force: true });
      throw new BusError('already_spent', 'this one-time token has already been spent');
    }
    return {
      token_id: tokenId,
      claim_id: claimId,
      claimed_by: claimant,
      claimed_at: now.toISOString(),
      revision: 1,
    };
  }

  finalize(receipt) {
    validateArgs(receipt?.token_id, receipt?.claimed_by);
    const claimPath = this._claimPath(receipt.token_id);
    const spentPath = this._spentPath(receipt.token_id);
    const existing = readJson(claimPath, null);
    if (!existing) {
      if (fs.existsSync(spentPath)) {
        throw new BusError('already_spent', 'this one-time token has already been spent');
      }
      throw new BusError('not_claimed', 'spend receipt is not active');
    }
    if (existing.claim_id !== receipt.claim_id || existing.claimed_by !== receipt.claimed_by) {
      throw new BusError('already_spent', 'spend receipt does not match active claim');
    }
    const spent = {
      token_id: receipt.token_id,
      claim_id: receipt.claim_id,
      claimed_by: receipt.claimed_by,
      claimed_at: existing.claimed_at,
      spent_at: this.now().toISOString(),
      state: SPEND_STATE_SPENT,
      revision: (receipt.revision ?? 1) + 1,
    };
    this._writeExclusive(spentPath, `${JSON.stringify(spent)}\n`);
    fs.rmSync(claimPath, { force: true });
  }

  abort(receipt) {
    validateArgs(receipt?.token_id, receipt?.claimed_by);
    const spentPath = this._spentPath(receipt.token_id);
    if (fs.existsSync(spentPath)) return;
    const claimPath = this._claimPath(receipt.token_id);
    const existing = readJson(claimPath, null);
    if (!existing) return;
    if (existing.claim_id !== receipt.claim_id || existing.claimed_by !== receipt.claimed_by) return;
    fs.rmSync(claimPath, { force: true });
  }
}
