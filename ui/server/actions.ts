import { ADDRESS, MAX_MENTIONS, roomAudience } from './attention.js';
import type { OperatorAttribution, UiMode } from './types.js';

/**
 * GoF Factory / Fixed Registry Table + Command:
 * Declares every permitted UI action, its required mode, strict schema validation,
 * and deterministic CLI argument construction. Unknown actions are rejected (400);
 * operator actions in readonly mode are rejected (403) at the server boundary.
 */

const ROOM_NAME_RE = /^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,79}$/;
const ADAPTER_NAME_RE = /^(ALL|[a-z][a-z0-9_-]{0,31})$/;
const EXTENSION_NAME_RE = /^[a-z0-9][a-z0-9-]{0,31}$/;
const MARKER_RE = /^[A-Z][A-Z0-9_-]{0,47}$/;
const NEEDS_SET = new Set(['none', 'answer', 'ack']);
const PRESENCE_SET = new Set(['active', 'viewing']);

export type ActionName =
  | 'doctor'
  | 'presence'
  | 'send'
  | 'reply'
  | 'ack'
  | 'room_create'
  | 'room_invite'
  | 'room_archive'
  | 'adapter_pause'
  | 'adapter_resume'
  | 'extension_pause'
  | 'extension_resume'
  | 'extension_restart'
  | 'extension_unquarantine'
  | 'protocol_reload';

export interface ActionError extends Error {
  readonly statusCode: number;
  readonly code: string;
}

export function createActionError(statusCode: number, code: string, message: string): ActionError {
  const err = new Error(message) as ActionError & { statusCode: number; code: string };
  err.statusCode = statusCode;
  err.code = code;
  return err;
}

export interface ActionDefinition {
  readonly mode: 'any' | 'operator';
  readonly refreshAfter: boolean;
  readonly allowExit4?: boolean;
  readonly toArgs: (
    payload: Readonly<Record<string, unknown>>,
    operator: OperatorAttribution | null,
  ) => string[];
}

function reqStr(payload: Readonly<Record<string, unknown>>, key: string, maxLen = 256): string {
  const val = payload[key];
  if (typeof val !== 'string' || val.trim().length === 0) {
    throw createActionError(400, 'invalid_payload', `Field "${key}" is required`);
  }
  const trimmed = key === 'body' ? val : val.trim();
  if (trimmed.length > maxLen) {
    throw createActionError(400, 'invalid_payload', `Field "${key}" exceeds max length ${maxLen}`);
  }
  return trimmed;
}

function optStr(payload: Readonly<Record<string, unknown>>, key: string, maxLen = 512): string | null {
  const val = payload[key];
  if (val === undefined || val === null || val === '') return null;
  if (typeof val !== 'string') {
    throw createActionError(400, 'invalid_payload', `Field "${key}" must be a string`);
  }
  const trimmed = val.trim();
  if (trimmed.length > maxLen) {
    throw createActionError(400, 'invalid_payload', `Field "${key}" exceeds max length ${maxLen}`);
  }
  return trimmed.length > 0 ? trimmed : null;
}

// Values used as positional CLI arguments must never become flags such as
// --profile or --config. Flag values are consumed separately by the CLI.
function positional(payload: Readonly<Record<string, unknown>>, key: string): string {
  const value = reqStr(payload, key, 128);
  if (value.startsWith('-')) throw createActionError(400, 'invalid_payload', `Invalid ${key}`);
  return value;
}

function operatorFlags(operator: OperatorAttribution | null): string[] {
  if (!operator) {
    throw createActionError(403, 'operator_required', 'Configured operator identity is required');
  }
  return ['--as-operator', '--operator-handle', operator.handle, '--operator-name', operator.name];
}

function submissionFlags(values: unknown, id: unknown): string[] {
  const args: string[] = [];
  if (id !== undefined) {
    if (typeof id !== 'string' || !/^[a-f0-9]{32}$/.test(id)) {
      throw createActionError(400, 'invalid_payload', 'Invalid submission ID');
    }
    args.push('--submission-id', id);
  }
  if (values === undefined) return args;
  if (!Array.isArray(values) || values.length > MAX_MENTIONS ||
      !values.every((v): v is string => typeof v === 'string' && ADDRESS.test(v))) {
    throw createActionError(400, 'invalid_payload', 'Invalid responder mailboxes');
  }
  for (const address of new Set(values)) args.push('--responder', address);
  return args;
}

export const ACTIONS: Readonly<Record<ActionName, ActionDefinition>> = {
  doctor: {
    mode: 'any',
    refreshAfter: false,
    allowExit4: true,
    toArgs(payload) {
      return payload['offline'] === true ? ['doctor', '--offline'] : ['doctor'];
    },
  },
  presence: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const args = ['identity', 'presence', ...operatorFlags(operator)];
      const viewingRoom = optStr(payload, 'viewing_room', 80);
      const clearViewing = payload['clear_viewing'] === true || (!viewingRoom && payload['presence'] !== 'viewing');
      if (clearViewing) {
        args.push('--clear-viewing');
      } else {
        if (viewingRoom) {
          if (!ROOM_NAME_RE.test(viewingRoom)) {
            throw createActionError(400, 'invalid_payload', 'Invalid viewing_room');
          }
          args.push('--viewing-room', viewingRoom);
        }
        const presence = optStr(payload, 'presence', 24) ?? (viewingRoom ? 'viewing' : 'active');
        if (!PRESENCE_SET.has(presence)) {
          throw createActionError(400, 'invalid_payload', 'Invalid presence value');
        }
        args.push('--presence', presence);
      }
      return args;
    },
  },
  send: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const to = optStr(payload, 'to', 128);
      const room = optStr(payload, 'room', 80);
      if (!to && !room) {
        throw createActionError(400, 'invalid_payload', 'Either "to" or "room" is required');
      }
      if (room && !ROOM_NAME_RE.test(room)) {
        throw createActionError(400, 'invalid_payload', 'Invalid room name');
      }
      const marker = (optStr(payload, 'marker', 48) ?? 'PROGRESS').toUpperCase();
      if (!MARKER_RE.test(marker)) {
        throw createActionError(400, 'invalid_payload', 'Invalid marker');
      }
      const subject = optStr(payload, 'subject', 200) ?? 'Update';
      const body = reqStr(payload, 'body', 32768);
      const target = to ?? room ?? '';
      const flags = submissionFlags(payload['responders'], payload['submissionId']);
      if (flags.includes('--responder') && !roomAudience({ room, to: target })) {
        throw createActionError(400, 'invalid_payload', 'Request named replies in a room');
      }
      const args = ['send', ...operatorFlags(operator), `--to=${target}`, `--marker=${marker}`,
        `--subject=${subject}`, `--body=${body}`, ...flags];
      if (room) args.push('--room', room);
      const thread = optStr(payload, 'thread', 128);
      if (thread) args.push('--thread', thread);
      const needs = optStr(payload, 'needs', 16);
      if (needs) {
        if (!NEEDS_SET.has(needs)) {
          throw createActionError(400, 'invalid_payload', 'Invalid needs value');
        }
        args.push('--needs', needs);
      }
      const replyTo = optStr(payload, 'reply_to', 128);
      if (replyTo) args.push('--reply-to', replyTo);
      const ttl = payload['ttl'];
      if (ttl !== undefined && ttl !== null && ttl !== '') {
        const ttlNum = Number(ttl);
        if (!Number.isInteger(ttlNum) || ttlNum < 1 || ttlNum > 604800) {
          throw createActionError(400, 'invalid_payload', 'Invalid ttl seconds');
        }
        args.push('--ttl', String(ttlNum));
      }
      return args;
    },
  },
  reply: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const id = reqStr(payload, 'id', 128);
      const body = reqStr(payload, 'body', 32768);
      const args = ['reply', ...operatorFlags(operator), `--id=${id}`, `--body=${body}`, ...submissionFlags(payload['responders'], payload['submissionId'])];
      const marker = optStr(payload, 'marker', 48);
      if (marker) {
        const upper = marker.toUpperCase();
        if (!MARKER_RE.test(upper)) {
          throw createActionError(400, 'invalid_payload', 'Invalid marker');
        }
        args.push('--marker', upper);
      }
      const needs = optStr(payload, 'needs', 16);
      if (needs) {
        if (marker?.toUpperCase() !== 'QUESTION' || needs !== 'answer') {
          throw createActionError(400, 'invalid_payload', 'Only a follow-up question can request an answer');
        }
        args.push('--needs', needs);
      }
      return args;
    },
  },
  ack: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const id = positional(payload, 'id');
      return ['ack', ...operatorFlags(operator), id];
    },
  },
  room_create: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const name = reqStr(payload, 'name', 80);
      if (!ROOM_NAME_RE.test(name)) {
        throw createActionError(400, 'invalid_payload', 'Invalid room name');
      }
      const args = ['room', 'create', ...operatorFlags(operator), name];
      const purpose = optStr(payload, 'purpose', 512);
      if (purpose) args.push('--purpose', purpose);
      if (payload['private'] === false) args.push('--public');
      return args;
    },
  },
  room_invite: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const room = reqStr(payload, 'room', 80);
      if (!ROOM_NAME_RE.test(room)) {
        throw createActionError(400, 'invalid_payload', 'Invalid room name');
      }
      const member = positional(payload, 'member');
      return ['room', 'invite', ...operatorFlags(operator), room, member];
    },
  },
  room_archive: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const room = reqStr(payload, 'room', 80);
      if (!ROOM_NAME_RE.test(room)) {
        throw createActionError(400, 'invalid_payload', 'Invalid room name');
      }
      return ['room', 'archive', ...operatorFlags(operator), room];
    },
  },
  adapter_pause: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const adapter = reqStr(payload, 'adapter', 32);
      if (!ADAPTER_NAME_RE.test(adapter)) {
        throw createActionError(400, 'invalid_payload', 'Invalid adapter name (expected adapter name or ALL)');
      }
      const args = ['pause', ...operatorFlags(operator), adapter];
      const reason = optStr(payload, 'reason', 512);
      if (reason) args.push('--reason', reason);
      return args;
    },
  },
  adapter_resume: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const adapter = reqStr(payload, 'adapter', 32);
      if (!ADAPTER_NAME_RE.test(adapter)) {
        throw createActionError(400, 'invalid_payload', 'Invalid adapter name (expected adapter name or ALL)');
      }
      const args = ['resume', ...operatorFlags(operator), adapter];
      const reason = optStr(payload, 'reason', 512);
      if (reason) args.push('--reason', reason);
      return args;
    },
  },
  extension_pause: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const name = reqStr(payload, 'name', 32);
      if (!EXTENSION_NAME_RE.test(name)) {
        throw createActionError(400, 'invalid_payload', 'Invalid extension name');
      }
      return ['extension', 'pause', ...operatorFlags(operator), name];
    },
  },
  extension_resume: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const name = reqStr(payload, 'name', 32);
      if (!EXTENSION_NAME_RE.test(name)) {
        throw createActionError(400, 'invalid_payload', 'Invalid extension name');
      }
      return ['extension', 'resume', ...operatorFlags(operator), name];
    },
  },
  extension_restart: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const name = reqStr(payload, 'name', 32);
      if (!EXTENSION_NAME_RE.test(name)) {
        throw createActionError(400, 'invalid_payload', 'Invalid extension name');
      }
      return ['extension', 'restart', ...operatorFlags(operator), name];
    },
  },
  extension_unquarantine: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(payload, operator) {
      const name = reqStr(payload, 'name', 32);
      if (!EXTENSION_NAME_RE.test(name)) {
        throw createActionError(400, 'invalid_payload', 'Invalid extension name');
      }
      return ['extension', 'unquarantine', ...operatorFlags(operator), name];
    },
  },
  protocol_reload: {
    mode: 'operator',
    refreshAfter: true,
    toArgs(_payload, operator) {
      return ['protocol', 'reload', ...operatorFlags(operator)];
    },
  },
};

export function resolveAction(
  actionName: string,
  mode: UiMode,
  payload: Readonly<Record<string, unknown>>,
  operator: OperatorAttribution | null,
): { readonly def: ActionDefinition; readonly args: string[] } {
  if (!Object.prototype.hasOwnProperty.call(ACTIONS, actionName)) {
    throw createActionError(400, 'unknown_action', `Unknown action "${actionName}"`);
  }
  const def = ACTIONS[actionName as ActionName];
  if (def.mode === 'operator' && mode !== 'operator') {
    throw createActionError(403, 'readonly_mode', `Action "${actionName}" requires operator mode`);
  }
  const args = def.toArgs(payload, operator);
  return { def, args };
}
