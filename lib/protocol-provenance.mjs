import { BusError } from './errors.mjs';
import { UNSAFE_KEYS, isPlainObject } from './util.mjs';

/** @import { GenericProtocolSource, ProtocolSourceProvenance } from 'agent-bus/protocol' */

const SOURCE_TYPE_RE = /^[a-z][a-z0-9_-]{0,31}$/;
const PAGE_ID_RE = /^\d{1,24}$/;
const CONTROL_CHAR_RE = /[\u0000-\u0008\u000b\u000c\u000e-\u001f]/;

/** @param {string} message @returns {never} */
function invalid(message) {
  throw new BusError('invalid_protocol', message);
}

/** @param {ProtocolSourceProvenance} source @returns {source is GenericProtocolSource} */
function isGenericSource(source) {
  return Object.hasOwn(source, 'type');
}

/** @param {unknown} value @param {number} maxBytes @param {string} label @returns {string} */
function checkText(value, maxBytes, label) {
  if (typeof value !== 'string' || !value.trim() || Buffer.byteLength(value) > maxBytes || CONTROL_CHAR_RE.test(value)) {
    invalid(`Invalid ${label}`);
  }
  return value.trim();
}

/**
 * Validate and normalize protocol bundle source provenance.
 *
 * Supports BOTH:
 *   1. Legacy Confluence form: `{ page_id, page_version, title }` (100% digest-compatible)
 *   2. Generic source provenance: `{ type, ref, version, title }`
 *
 * @param {ProtocolSourceProvenance | undefined} source
 * @returns {ProtocolSourceProvenance | undefined}
 */
export function normalizeBundleSource(source) {
  if (source === undefined) return undefined;
  if (!isPlainObject(source)) invalid('source must be an object');
  const keys = Object.keys(source);
  for (const key of keys) {
    if (UNSAFE_KEYS.includes(key)) invalid(`Unknown source field ${key}`);
  }

  // Generic source provenance: { type, ref, version, title }
  if (isGenericSource(source)) {
    const allowed = ['type', 'ref', 'version', 'title'];
    for (const key of keys) {
      if (!allowed.includes(key)) invalid(`Unknown source field ${key}`);
    }
    if (typeof source.type !== 'string' || !SOURCE_TYPE_RE.test(source.type)) {
      invalid('Invalid source type');
    }
    const ref = checkText(source.ref, 512, 'source ref');
    let version;
    if (typeof source.version === 'number') {
      if (!Number.isSafeInteger(source.version) || source.version < 1) {
        invalid('Invalid source version');
      }
      version = source.version;
    } else if (typeof source.version === 'string') {
      version = checkText(source.version, 128, 'source version');
    } else {
      invalid('Invalid source version');
    }
    const title = checkText(source.title, 220, 'source title');
    return { type: source.type, ref, version, title };
  }

  // Legacy Confluence form: { page_id, page_version, title }
  const allowed = ['page_id', 'page_version', 'title'];
  for (const key of keys) {
    if (!allowed.includes(key)) invalid(`Unknown source field ${key}`);
  }
  if (
    !Number.isSafeInteger(source.page_version)
    || source.page_version < 1
    || typeof source.page_id !== 'string'
    || !PAGE_ID_RE.test(source.page_id)
  ) {
    invalid('Invalid Confluence page reference');
  }
  const title = checkText(source.title, 220, 'source title');
  return { page_id: source.page_id, page_version: source.page_version, title };
}
