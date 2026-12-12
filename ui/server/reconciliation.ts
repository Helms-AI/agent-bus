/**
 * Single-flight reads for one group of related data. Polls join the current
 * read. Pushes during a read request one trailing pass to observe changes
 * that arrived after the tool took its snapshot.
 */
export class Reconciliation {
  private inFlight: Promise<void> | null = null;
  private pending: ReturnType<typeof setTimeout> | null = null;
  private dirty = false;

  constructor(
    private readonly read: () => Promise<void>,
    private readonly onError: (error: unknown) => void,
  ) {}

  request(): void {
    if (this.inFlight) {
      this.dirty = true;
    } else if (!this.pending) {
      this.pending = setTimeout(() => {
        this.pending = null;
        this.poll();
      }, 25);
    }
  }

  poll(): void {
    if (!this.inFlight) void this.run().catch(this.onError);
  }

  run(): Promise<void> {
    if (this.inFlight) return this.inFlight;
    this.cancelPending();
    this.inFlight = this.read().finally(() => {
      this.inFlight = null;
      if (this.dirty) this.request();
    });
    return this.inFlight;
  }

  cancelPending(): void {
    if (this.pending) clearTimeout(this.pending);
    this.pending = null;
    this.dirty = false;
  }
}
