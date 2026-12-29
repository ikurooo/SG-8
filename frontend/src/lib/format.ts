/** Binary size, e.g. "64.0 MiB". Same notation as the command line tool. */
export function formatSize(bytes: number): string {
	if (!Number.isFinite(bytes) || bytes < 0) return '–';
	if (bytes < 1024) return `${Math.round(bytes)} B`;
	const units = ['KiB', 'MiB', 'GiB', 'TiB'];
	let value = bytes / 1024;
	let unit = 0;
	while (value >= 1024 && unit < units.length - 1) {
		value /= 1024;
		unit++;
	}
	return `${value.toFixed(1)} ${units[unit]}`;
}

/** Speed in decimal MB/s, the unit used by the KPIs. */
export function formatSpeed(bytesPerSecond: number): string {
	if (!Number.isFinite(bytesPerSecond) || bytesPerSecond <= 0) return '';
	return `${(bytesPerSecond / 1e6).toFixed(1)} MB/s`;
}

/** "45 s", "3 min 05 s", "1 h 02 min". */
export function formatDuration(seconds: number): string {
	if (!Number.isFinite(seconds) || seconds < 0) return '';
	const s = Math.round(seconds);
	if (s < 60) return `${s} s`;
	if (s < 3600) return `${Math.floor(s / 60)} min ${String(s % 60).padStart(2, '0')} s`;
	return `${Math.floor(s / 3600)} h ${String(Math.floor((s % 3600) / 60)).padStart(2, '0')} min`;
}

/** Remaining time for a transfer, or '' while the speed is still unknown. */
export function eta(totalBytes: number, doneBytes: number, bytesPerSecond: number): string {
	if (bytesPerSecond <= 0 || doneBytes >= totalBytes) return '';
	return formatDuration((totalBytes - doneBytes) / bytesPerSecond);
}

/** Percentage saved by compression, or null if the file was not compressed. */
export function savingPercent(size: number, compressedSize?: number): number | null {
	if (!compressedSize || compressedSize <= 0 || size <= 0) return null;
	return Math.max(0, ((size - compressedSize) / size) * 100);
}

export function formatDate(iso: string): string {
	const d = new Date(iso);
	if (Number.isNaN(d.getTime())) return iso;
	return d.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

/** Percentage 0..100 for a progress bar. */
export function percent(done: number, total: number): number {
	if (total <= 0) return 0;
	return Math.min(100, Math.max(0, (done / total) * 100));
}
