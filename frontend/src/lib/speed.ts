/** Transfer speed over a sliding time window. The clock is passed in, so it is easy to test. */
export class SpeedMeter {
	private samples: { t: number; bytes: number }[] = [];

	constructor(private windowMs = 5000) {}

	/** Records that `bytes` bytes had been transferred at time t (milliseconds). */
	add(t: number, bytes: number): void {
		this.samples.push({ t, bytes });
		while (this.samples.length > 2 && t - this.samples[0].t > this.windowMs) this.samples.shift();
	}

	/** Bytes per second over the window; 0 until there are two samples apart in time. */
	bytesPerSecond(): number {
		if (this.samples.length < 2) return 0;
		const first = this.samples[0];
		const last = this.samples[this.samples.length - 1];
		const seconds = (last.t - first.t) / 1000;
		if (seconds <= 0) return 0;
		return Math.max(0, (last.bytes - first.bytes) / seconds); // a retried part can make the total go down
	}

	reset(): void {
		this.samples = [];
	}
}
