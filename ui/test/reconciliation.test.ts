import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Reconciliation } from '../server/reconciliation';

interface DeferredRead {
  readonly result: Promise<void>;
  readonly finish: () => void;
  readonly fail: (error: Error) => void;
}

function deferRead(): DeferredRead {
  let finish!: DeferredRead['finish'];
  let fail!: DeferredRead['fail'];
  const result = new Promise<void>((resolve, reject) => { finish = resolve; fail = reject; });
  return { result, finish, fail };
}

describe('Console reconciliation scheduling', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it('coalesces requests, joins in-flight polls, and reconciles once after a push during a read', async () => {
    const first = deferRead();
    const second = deferRead();
    const read = vi.fn<() => Promise<void>>().mockReturnValueOnce(first.result).mockReturnValueOnce(second.result);
    const onError = vi.fn();
    const reconciliation = new Reconciliation(read, onError);

    reconciliation.request();
    reconciliation.request();
    await vi.advanceTimersByTimeAsync(24);
    expect(read).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(read).toHaveBeenCalledOnce();
    const current = reconciliation.run();
    expect(reconciliation.run()).toBe(current);
    reconciliation.poll();
    reconciliation.request();
    reconciliation.request();
    expect(read).toHaveBeenCalledOnce();

    first.finish();
    await current;
    await vi.advanceTimersByTimeAsync(25);
    expect(read).toHaveBeenCalledTimes(2);
    const trailing = reconciliation.run();
    second.finish();
    await trailing;
    await vi.advanceTimersByTimeAsync(100);
    expect(read).toHaveBeenCalledTimes(2);
    expect(onError).not.toHaveBeenCalled();
  });

  it('reports background failures and still retries when a newer revision is waiting', async () => {
    const first = deferRead();
    const read = vi.fn<() => Promise<void>>().mockReturnValueOnce(first.result).mockResolvedValue(undefined);
    const onError = vi.fn();
    const reconciliation = new Reconciliation(read, onError);

    reconciliation.poll();
    reconciliation.request();
    const failure = new Error('Provider temporarily disconnected');
    first.fail(failure);
    await vi.advanceTimersByTimeAsync(0);
    expect(onError).toHaveBeenCalledExactlyOnceWith(failure);
    expect(read).toHaveBeenCalledOnce();

    await vi.advanceTimersByTimeAsync(25);
    expect(read).toHaveBeenCalledTimes(2);
    expect(onError).toHaveBeenCalledOnce();
  });

  it('cancels deferred reads and pushes queued during shutdown', async () => {
    const pending = deferRead();
    const read = vi.fn<() => Promise<void>>().mockReturnValue(pending.result);
    const onError = vi.fn();
    const reconciliation = new Reconciliation(read, onError);
    reconciliation.request();
    reconciliation.cancelPending();
    await vi.advanceTimersByTimeAsync(25);
    expect(read).not.toHaveBeenCalled();

    reconciliation.request();
    const running = reconciliation.run();
    expect(read).toHaveBeenCalledOnce();
    reconciliation.request();
    reconciliation.cancelPending();
    pending.finish();
    await running;
    await vi.advanceTimersByTimeAsync(25);
    expect(read).toHaveBeenCalledOnce();
    expect(onError).not.toHaveBeenCalled();
  });
});
