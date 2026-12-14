import { spawn } from 'node:child_process';
import { BoundedLines } from './lines.js';
import type { OperatorTransport, OperatorTransportObserver } from './operator-client.js';

export interface OperatorProcessOptions {
  readonly executable: string;
  readonly profile: string | null;
  readonly environment: NodeJS.ProcessEnv;
}

export function openOperatorProcess(
  options: OperatorProcessOptions,
  observer: OperatorTransportObserver,
): OperatorTransport {
  const args = options.profile ? ['--profile', options.profile, 'mcp'] : ['mcp'];
  const child = spawn(options.executable, args, {
    env: options.environment,
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  const lines = new BoundedLines(64 * 1024 * 1024);
  child.stdout.on('data', (chunk: Buffer) => lines.push(chunk, observer.onLine));
  child.stderr.resume();
  child.once('exit', () => observer.onClose(new Error('MCP subprocess exited')));
  child.stdout.once('end', () => observer.onClose(new Error('MCP output closed')));
  child.on('error', observer.onClose);
  child.stdin.on('error', observer.onClose);
  child.stdout.on('error', observer.onClose);
  child.stderr.on('error', observer.onClose);
  return {
    send(line) {
      if (!child.stdin.writable) throw new Error('MCP stdio transport is not open');
      child.stdin.write(line + '\n');
    },
    close() {
      if (child.exitCode === null && !child.killed) child.kill('SIGTERM');
    },
  };
}
