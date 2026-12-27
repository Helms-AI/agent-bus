// @vitest-environment node
import { EventEmitter } from 'node:events';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const bridge = vi.hoisted(() => ({
  start: vi.fn<() => Promise<void>>(),
  stop: vi.fn<() => Promise<void>>(),
  listen: vi.fn<(port: number, host: string, ready: () => void) => void>(),
  close: vi.fn<(done: () => void) => void>(),
}));
const server = new EventEmitter();
const signals = new EventEmitter();
const exit = vi.fn<(code: number) => void>();
vi.mock('../server/config.js', () => ({
  loadConfig: () => ({ port: 4900, host: 'localhost', mode: 'readonly' }),
}));
vi.mock('../server/namespaces.js', () => ({
  attachProfileReloadSignal: () => () => {},
  NamespaceBridges: class {
    start = bridge.start;
    stop = bridge.stop;
  },
}));
vi.mock('../server/http.js', () => ({
  createUiHttpServer: () => Object.assign(server, { listen: bridge.listen, close: bridge.close }),
}));

beforeEach(() => {
  vi.resetModules();
  vi.resetAllMocks();
  vi.spyOn(console, 'log').mockImplementation(() => undefined);
  vi.spyOn(console, 'error').mockImplementation(() => undefined);
  // Preserve the test worker's real signal handlers and exit function.
  vi.stubGlobal('process', Object.create(process, {
    once: { value: signals.once.bind(signals) },
    exit: { value: exit },
  }));
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  server.removeAllListeners();
  signals.removeAllListeners();
});

describe('Console entrypoint lifecycle', () => {
  it.each(['SIGINT', 'SIGTERM'])('drains both HTTP and subscriptions before exiting on %s', async signal => {
    let completeStop = (): void => { throw new Error("missing stop callback"); };
    bridge.stop.mockReturnValueOnce(new Promise<void>(done => { completeStop = done; }));
    await import('../server/index.js');
    expect(bridge.listen).toHaveBeenCalledWith(4900, 'localhost', expect.any(Function));
    expect(bridge.start).not.toHaveBeenCalled();
    bridge.listen.mock.calls[0]![2]();
    await Promise.resolve();
    expect(bridge.start).toHaveBeenCalledTimes(1);
    expect(console.log).toHaveBeenCalledWith(expect.stringContaining('mode=readonly'));
    signals.emit(signal);
    signals.emit(signal);
    expect(bridge.close).toHaveBeenCalledTimes(1);
    expect(bridge.stop).toHaveBeenCalledTimes(1);
    const finish = bridge.close.mock.calls[0]![0];
    if (signal === 'SIGTERM') finish();
    else completeStop();
    await Promise.resolve();
    expect(exit).not.toHaveBeenCalled();
    if (signal === 'SIGTERM') completeStop();
    else finish();
    await vi.waitFor(() => expect(exit).toHaveBeenCalledWith(0));
  });

  it('does not start a connection if the listener cannot bind', async () => {
    bridge.listen.mockImplementation(() => { server.emit('error', new Error('address in use')); });
    await import('../server/index.js');
    await vi.waitFor(() => expect(exit).toHaveBeenCalledWith(1));
    expect(console.error).toHaveBeenCalledWith('address in use');
    expect(bridge.start).not.toHaveBeenCalled();
    expect(signals.listenerCount('SIGTERM')).toBe(0);
  });

  it('reports non-Error startup failures after a successful bind', async () => {
    bridge.listen.mockImplementation((_port, _host, ready) => ready());
    bridge.start.mockRejectedValueOnce('profile unavailable');
    await import('../server/index.js');
    await vi.waitFor(() => expect(exit).toHaveBeenCalledWith(1));
    expect(console.error).toHaveBeenCalledWith('profile unavailable');
  });
});
