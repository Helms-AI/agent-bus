// @vitest-environment node
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { CliBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';

function fixtureRunner(dir: string): string {
  const bin = join(dir, 'fixture-bus');
  writeFileSync(bin, [
    '#!/usr/bin/env node',
    'const argv = process.argv.slice(2);',
    'const action = argv[2];',
    'switch (action) {',
    '  case "silent": break;',
    '  case "stall": setInterval(() => {}, 1000); break;',
    '  case "doctor": console.log(JSON.stringify({ warning: true })); process.exitCode = 4; break;',
    '  case "bad-doctor": console.log("not valid JSON"); process.exitCode = 4; break;',
    '  case "failure":',
    '    console.error(JSON.stringify({error: {message: "unavailable Bear" + "er " + "F".repeat(20)}}));',
    '    process.exitCode = 1; break;',
    '  default: console.log(JSON.stringify({ argv, operator: process.env.AGENT_BUS_OPERATOR_HANDLE }));',
    '}',
  ].join('\n'), { mode: 0o700 });
  return bin;
}

describe('Console CLI transport with an isolated executable', () => {
  it.skipIf(process.platform === 'win32')('passes profile and trusted attribution, recognizes partial results, and scrubs process errors', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-cli-'));
    const source = new CliBusSource(loadConfig({ AGENT_BUS_BIN: fixtureRunner(dir), AGENT_BUS_PROFILE: 'review' }));
    try {
      await expect(source.runCli(['echo'], {
        envExtra: { AGENT_BUS_OPERATOR_HANDLE: 'reviewer' },
      })).resolves.toEqual({ argv: ['--profile', 'review', 'echo', '--json'], operator: 'reviewer' });
      await expect(source.runCli(['silent'])).resolves.toEqual({});
      await expect(source.callTool('doctor', { offline: true })).resolves.toEqual({ warning: true });
      await expect(source.runCli(['doctor'])).rejects.toThrow('{"warning":true}');
      await expect(source.runCli(['bad-doctor'], { allowExit4: true })).rejects.toThrow('not valid JSON');
      await expect(source.runCli(['failure'])).rejects.toThrow(/^unavailable \[REDACTED\]$/);
      await expect(source.callTool('unregistered')).rejects.toThrow('CLI fallback does not support');
    } finally {
      await source.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it.skipIf(process.platform === 'win32')('preserves operator read options when falling back to CLI commands', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-cli-options-'));
    const source = new CliBusSource(loadConfig({ AGENT_BUS_BIN: fixtureRunner(dir), AGENT_BUS_PROFILE: 'review' }));
    const cases = [
      ['status', {}, ['status']],
      ['identity_list', {}, ['identity', 'list']],
      ['room_list', {}, ['room', 'list', '--all']],
      ['room_members', { name: 'named-room' }, ['room', 'members', 'named-room']],
      ['inbox', {}, ['inbox']],
      ['reactions', {}, ['reactions', '--limit', '500']],
      ['requests', {}, ['requests']],
      ['timeouts', {}, ['timeouts']],
      ['records', { action: 'status' }, ['records', 'status']],
      ['protocol_show', {}, ['protocol', 'show']],
      ['extension_list', {}, ['extension', 'list']],
      ['extension_logs', { name: 'relay' }, ['extension', 'logs', 'relay']],
      ['config_explain', {}, ['config', 'explain']],
      ['status', { no_register: true, transport_only: true }, ['status', '--no-register', '--transport-only']],
      ['room_list', { state: 'archived', no_register: true }, ['room', 'list', '--state', 'archived', '--no-register']],
      ['room_members', { room: 'review-room' }, ['room', 'members', 'review-room']],
      ['inbox', { all: true, peek: true, latest: true, limit: 5 }, ['inbox', '--all', '--peek', '--latest', '--limit', '5']],
      ['reactions', { no_register: true }, ['reactions', '--limit', '500', '--no-register']],
      ['records', {}, ['records', 'list']],
      ['protocol_versions', {}, ['protocol', 'versions']],
      ['protocol_status', {}, ['protocol', 'status', '--agents']],
      ['extension_supervisor_status', {}, ['extension', 'supervisor']],
      ['extension_health', { name: 'relay' }, ['extension', 'health', 'relay']],
      ['extension_health', {}, ['extension', 'health']],
      ['extension_dlq', {}, ['extension', 'dlq', 'list']],
      ['extension_dlq', { name: 'relay' }, ['extension', 'dlq', 'list', 'relay']],
      ['extension_logs', { name: 'relay', lines: 12 }, ['extension', 'logs', 'relay', '--lines', '12']],
      ['enroll_pending', {}, ['enroll', 'pending']],
      ['enroll_auto_status', {}, ['enroll', 'auto-status']],
      ['config_explain', { no_register: true }, ['config', 'explain', '--no-register']],
      ['service_status', {}, ['service', 'status']],
      ['update_status', {}, ['update', 'status']],
    ] as const;
    try {
      for (const [tool, args, expected] of cases) {
        await expect(source.callTool(tool, args)).resolves.toMatchObject({
          argv: ['--profile', 'review', ...expected, '--json'],
        });
      }
      await expect(source.callTool('room_members', { name: '--help' })).rejects.toThrow('Invalid room name');
    } finally {
      await source.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it.skipIf(process.platform === 'win32')('cancels active commands on stop and opens a fresh process after restart', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-cli-cancel-'));
    const source = new CliBusSource(loadConfig({ AGENT_BUS_BIN: fixtureRunner(dir), AGENT_BUS_PROFILE: 'review' }));
    try {
      await source.start();
      const running = expect(source.runCli(['stall'])).rejects.toThrow(/aborted/i);
      await source.stop();
      await running;
      await expect(source.runCli(['echo'])).rejects.toThrow('CLI source stopped');
      await expect(source.callTool('status')).rejects.toThrow('CLI source stopped');
      await source.start();
      await expect(source.runCli(['echo'])).resolves.toMatchObject({ argv: ['--profile', 'review', 'echo', '--json'] });
    } finally {
      await source.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
