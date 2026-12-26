import type { Api } from './api';
import { abortError, sleep } from './async';
import type { DownloadResponse, FileStatus } from './types';

export interface WaitOptions {
	signal?: AbortSignal;
	/** Called while the file is being prepared, with its current status. */
	onStatus?: (status: FileStatus) => void;
	/** Give up after this long (default 15 minutes). */
	timeoutMs?: number;
	sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
	now?: () => number;
}

/**
 * Asks for a download link until the server has one. A compressed file is restored
 * first, which takes a while: the server answers "not yet" and this polls.
 */
export async function waitForDownloadUrl(
	api: Api,
	fileId: string,
	opt: WaitOptions = {}
): Promise<DownloadResponse & { url: string }> {
	const wait = opt.sleep ?? sleep;
	const now = opt.now ?? Date.now;
	const deadline = now() + (opt.timeoutMs ?? 15 * 60_000);

	for (;;) {
		if (opt.signal?.aborted) throw abortError();
		const res = await api.getDownload(fileId);
		if (res.url) return res as DownloadResponse & { url: string };

		opt.onStatus?.(res.status);
		if (now() >= deadline) throw new Error('The file was not ready in time. Try again later.');
		await wait(Math.max(1, res.retryAfterSeconds ?? 2) * 1000, opt.signal);
	}
}

/**
 * Starts the browser's own download for a link. The server's Content-Disposition
 * header makes the browser save the file under its real name and handles big
 * files and resuming without holding them in memory.
 */
export function triggerBrowserDownload(url: string, fileName: string): void {
	const a = document.createElement('a');
	a.href = url;
	a.download = fileName;
	a.rel = 'noopener';
	document.body.appendChild(a);
	a.click();
	a.remove();
}
