import { StringDecoder } from 'node:string_decoder';

type LineConsumer = (line: string) => void;

/**
 * Process each byte once. A partial UTF-8 character may straddle reads.
 * Discard oversized records through the next newline, never parse a suffix
 * as a separate event or hold an unbounded partial record in memory.
 */
export class BoundedLines {
  private readonly decoder = new StringDecoder('utf8');
  private remainder = '';
  private bytes = 0;

  constructor(private readonly limit: number) {}

  push(chunk: Buffer, consume: LineConsumer): void {
    let start = 0;
    while (start < chunk.length) {
      const end = chunk.indexOf(10, start);
      if (end === start && this.bytes === 0) {
        start++;
        continue;
      }
      const part = chunk.subarray(start, end < 0 ? chunk.length : end);
      this.bytes += part.length;
      if (this.bytes <= this.limit) {
        this.remainder += this.decoder.write(part);
      } else {
        this.remainder = '';
      }
      if (end < 0) return;
      const tail = this.decoder.end();
      if (this.bytes <= this.limit && this.bytes > 0) consume(this.remainder + tail);
      this.remainder = '';
      this.bytes = 0;
      start = end + 1;
    }
  }
}
