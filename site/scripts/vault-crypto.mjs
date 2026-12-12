// Zero-dependency AES-256-GCM + scrypt encrypted vault helper (plugin-forge-vault-v1).
// Used by setup-github-deploy.mjs to decrypt Helms-AI/plugin-deploy-vault strictly in memory.

import crypto from 'node:crypto';

export const VAULT_FORMAT = 'plugin-forge-vault-v1';
export const VAULT_CIPHER = 'aes-256-gcm';
// Existing encrypted vaults authenticate this exact identifier across repository transfers.
export const DEFAULT_AAD = 'ryanhelms/plugin-deploy-vault:v1';
const KDF_PARAMS = { N: 32768, r: 8, p: 1, keyLen: 32 };

export function generateVaultKey() {
  return `fgv1_${crypto.randomBytes(32).toString('base64url')}`;
}

function deriveKey(passphrase, salt, params = KDF_PARAMS) {
  const secret = String(passphrase ?? '').trim();
  if (secret.length < 16) {
    throw new Error('FORGE_VAULT_KEY must be at least 16 characters');
  }
  return crypto.scryptSync(secret, salt, params.keyLen, {
    N: params.N,
    r: params.r,
    p: params.p,
    maxmem: 128 * 1024 * 1024,
  });
}

export function normalizeVaultPayload(payload = {}) {
  const actionsSecrets = {};
  for (const [k, v] of Object.entries(payload.actionsSecrets ?? {})) {
    const val = String(v ?? '').trim();
    if (val) actionsSecrets[k] = val;
  }
  const dependabotSecrets = {};
  for (const [k, v] of Object.entries(payload.dependabotSecrets ?? {})) {
    const val = String(v ?? '').trim();
    if (val) dependabotSecrets[k] = val;
  }
  return {
    version: 1,
    updatedAt: payload.updatedAt || new Date().toISOString(),
    actionsSecrets,
    dependabotSecrets,
  };
}

export function encryptVault(payload, key, { aad = DEFAULT_AAD } = {}) {
  const normalized = normalizeVaultPayload(payload);
  const salt = crypto.randomBytes(32);
  const iv = crypto.randomBytes(12);
  const derived = deriveKey(key, salt, KDF_PARAMS);

  const cipher = crypto.createCipheriv(VAULT_CIPHER, derived, iv);
  cipher.setAAD(Buffer.from(aad, 'utf8'));
  const plaintext = Buffer.from(JSON.stringify(normalized), 'utf8');
  const encrypted = Buffer.concat([cipher.update(plaintext), cipher.final()]);
  const tag = cipher.getAuthTag();

  derived.fill(0);
  plaintext.fill(0);

  return {
    format: VAULT_FORMAT,
    initialized: true,
    cipher: VAULT_CIPHER,
    kdf: 'scrypt',
    kdfParams: { ...KDF_PARAMS },
    aad,
    updatedAt: normalized.updatedAt,
    secretNames: {
      actions: Object.keys(normalized.actionsSecrets).sort(),
      dependabot: Object.keys(normalized.dependabotSecrets).sort(),
    },
    salt: salt.toString('base64'),
    iv: iv.toString('base64'),
    tag: tag.toString('base64'),
    ciphertext: encrypted.toString('base64'),
  };
}

export function validateVaultEnvelope(envelope) {
  const errors = [];
  if (!envelope || typeof envelope !== 'object') {
    return { ok: false, initialized: false, errors: ['Vault envelope must be a JSON object'] };
  }
  if (envelope.format !== VAULT_FORMAT) {
    errors.push(`Unsupported vault format "${envelope.format ?? ''}"`);
  }
  if (envelope.initialized === false) {
    return { ok: errors.length === 0, initialized: false, errors };
  }
  if (envelope.cipher !== VAULT_CIPHER) {
    errors.push(`Unsupported cipher "${envelope.cipher ?? ''}"`);
  }
  if (envelope.kdf !== 'scrypt') {
    errors.push(`Unsupported kdf "${envelope.kdf ?? ''}"`);
  }
  for (const field of ['salt', 'iv', 'tag', 'ciphertext', 'aad']) {
    if (typeof envelope[field] !== 'string' || envelope[field].length === 0) {
      errors.push(`Missing required envelope field "${field}"`);
    }
  }
  if ('actionsSecrets' in envelope || 'dependabotSecrets' in envelope || 'secrets' in envelope) {
    errors.push('Plaintext secret fields detected in vault envelope');
  }
  return {
    ok: errors.length === 0,
    initialized: true,
    secretNames: envelope.secretNames ?? { actions: [], dependabot: [] },
    errors,
  };
}

export function decryptVault(envelope, key) {
  const check = validateVaultEnvelope(envelope);
  if (!check.ok) {
    throw new Error(`Invalid vault envelope: ${check.errors.join('; ')}`);
  }
  if (!check.initialized) {
    throw new Error('Vault is not initialized yet. Run `npm run vault:init` in Helms-AI/plugin-deploy-vault.');
  }

  const salt = Buffer.from(envelope.salt, 'base64');
  const iv = Buffer.from(envelope.iv, 'base64');
  const tag = Buffer.from(envelope.tag, 'base64');
  const ciphertext = Buffer.from(envelope.ciphertext, 'base64');
  const params = envelope.kdfParams || KDF_PARAMS;
  const derived = deriveKey(key, salt, params);

  try {
    const decipher = crypto.createDecipheriv(VAULT_CIPHER, derived, iv);
    decipher.setAAD(Buffer.from(envelope.aad, 'utf8'));
    decipher.setAuthTag(tag);
    const decrypted = Buffer.concat([decipher.update(ciphertext), decipher.final()]);
    const parsed = JSON.parse(decrypted.toString('utf8'));
    decrypted.fill(0);
    return normalizeVaultPayload(parsed);
  } catch {
    throw new Error('Failed to decrypt vault: wrong FORGE_VAULT_KEY or tampered ciphertext');
  } finally {
    derived.fill(0);
  }
}
