// FIFO concurrency limiter for app -> host tools/call. The host allows 4
// in-flight calls per view; agy-x stays at 3 to leave headroom for the SDK's
// own requests (ping, size-changed acknowledgements).
export const MAX_IN_FLIGHT = 3;

export class CallQueue {
  private active = 0;
  private waiting: Array<() => void> = [];
  private peak = 0;
  private readonly limit: number;

  constructor(limit: number = MAX_IN_FLIGHT) {
    if (!(limit >= 1)) throw new Error("limit must be >= 1");
    this.limit = limit;
  }

  get inFlight(): number {
    return this.active;
  }

  get peakInFlight(): number {
    return this.peak;
  }

  get pending(): number {
    return this.waiting.length;
  }

  async run<T>(task: () => Promise<T>): Promise<T> {
    if (this.active >= this.limit) {
      // The finishing task hands its slot over (active stays counted), so a
      // call arriving before the waiter resumes cannot take it too.
      await new Promise<void>((resolve) => this.waiting.push(resolve));
    } else {
      this.active++;
    }
    if (this.active > this.peak) this.peak = this.active;
    try {
      return await task();
    } finally {
      const next = this.waiting.shift();
      if (next) next();
      else this.active--;
    }
  }
}
