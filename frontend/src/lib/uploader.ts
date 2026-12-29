import type { Api } from './api';
import { ApiError } from './api';
import { isAbort, runPool, sleep } from './async';
import { PARTS_IN_PARALLEL } from './config';
import { SpeedMeter } from './speed';
import type { CompletePart, FileInfo } from './types';

/** An upload of one part failed. */
export class HttpError extends Error {
	constructor(
		readonly status: number,
		message: string,
		/** False when trying again cannot help. */
		readonly retryable = true
	) {
		super(message);
		this.name = 'HttpError';
	}
}

/** Sends one part to its pre-signed URL and returns the ETag S3 answered with. */
export type PutPart = (
	url: string,
	body: Blob,
	opt: { signal: AbortSignal; onProgress: (loadedBytes: number) => void }
) => Promise<string>;

/** The real thing: XMLHttpRequest, because fetch cannot report upload progress. */
export const putPartXhr: PutPart = (url, body, { signal, onProgress }) =>
	new Promise<string>((resolve, reject) => {
		if (signal.aborted) return reject(new DOMException('Aborted', 'AbortError'));
		const xhr = new XMLHttpRequest();
		const onAbort = () => xhr.abort();
		const done = () => signal.removeEventListener('abort', onAbort);
		signal.addEventListener('abort', onAbort, { once: true });

		xhr.open('PUT', url);
		xhr.upload.onprogress = (e) => onProgress(e.loaded);
		xhr.onload = () => {
			done();
			if (xhr.status >= 200 && xhr.status < 300) {
				const etag = xhr.getResponseHeader('ETag');
				if (etag) resolve(etag);
				else {
					reject(
						new HttpError(
							xhr.status,
							'The browser cannot read the ETag header of the part. The bucket needs a CORS rule that exposes ETag.',
							false
						)
					);
				}
			} else {
				reject(new HttpError(xhr.status, `Uploading a part failed (HTTP ${xhr.status})`));
			}
		};
		xhr.onerror = () => {
			done();
			reject(new HttpError(0, 'Network error while uploading a part'));
		};
		xhr.ontimeout = xhr.onerror;
		xhr.onabort = () => {
			done();
			reject(new DOMException('Aborted', 'AbortError'));
		};
		xhr.send(body);
	});

export interface UploadProgress {
	bytesDone: number;
	totalBytes: number;
	partsDone: number;
	partCount: number;
	bytesPerSecond: number;
}

export type UploadPhase = 'preparing' | 'uploading' | 'completing';

export interface SessionCallbacks {
	/** The upload exists on the server (a new one, or the one being resumed). */
	onPlan?(plan: { fileId: string; partCount: number; alreadyUploaded: number }): void;
	onPhase?(phase: UploadPhase): void;
	onProgress?(progress: UploadProgress): void;
}

export interface SessionOptions {
	/** Continue this interrupted upload instead of starting a new one. */
	resumeFileId?: string;
	parallel?: number;
	/** Extra attempts per part after a failure. */
	retries?: number;
	backoffMs?: number;
	putPart?: PutPart;
	now?: () => number;
	sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
}

/** Length of part n (1-based): all parts have partSize bytes except the last one. */
export function partLength(n: number, partSize: number, fileSize: number): number {
	return Math.min(partSize, fileSize - (n - 1) * partSize);
}

/**
 * One file on its way to the server. run() can be called again after a failure or
 * a cancel: the session remembers which parts are done and only sends the rest.
 */
export class UploadSession {
	fileId: string | undefined;

	private uploadId = '';
	private partSize = 0;
	private partCount = 0;
	private etags = new Map<number, string>();
	private urls = new Map<number, string>();
	private inflight = new Map<number, number>();
	private meter = new SpeedMeter();
	private lastEmit = 0;

	constructor(
		private api: Api,
		private file: File,
		private cb: SessionCallbacks = {},
		private opt: SessionOptions = {}
	) {
		this.fileId = opt.resumeFileId;
	}

	/** True when every part is on the server (only the final step may be missing). */
	get allPartsUploaded(): boolean {
		return this.partCount > 0 && this.etags.size === this.partCount;
	}

	async run(signal: AbortSignal): Promise<FileInfo> {
		this.cb.onPhase?.('preparing');
		this.meter.reset();

		if (this.partCount === 0 && !this.fileId) {
			await this.create();
		} else if (!this.allPartsUploaded) {
			await this.syncWithServer(); // resume, or retry after a failure: ask what the server has
		}

		if (!this.allPartsUploaded) {
			this.cb.onPhase?.('uploading');
			const todo: number[] = [];
			for (let n = 1; n <= this.partCount; n++) if (!this.etags.has(n)) todo.push(n);
			this.emit(true);
			await runPool(
				todo,
				this.opt.parallel ?? PARTS_IN_PARALLEL,
				(n, s) => this.uploadPart(n, s),
				signal
			);
		}

		this.cb.onPhase?.('completing');
		const parts: CompletePart[] = [...this.etags.entries()]
			.sort((a, b) => a[0] - b[0])
			.map(([partNumber, etag]) => ({ partNumber, etag }));
		return this.api.completeUpload(this.fileId!, this.uploadId, parts);
	}

	private async create(): Promise<void> {
		const res = await this.api.createUpload({
			fileName: this.file.name,
			fileSize: this.file.size,
			mimeType: this.file.type || undefined
		});
		this.fileId = res.fileId;
		this.uploadId = res.uploadId;
		this.partSize = res.partSize;
		this.partCount = res.partCount;
		this.urls = new Map(res.parts.map((p) => [p.partNumber, p.url]));
		this.etags.clear();
		this.cb.onPlan?.({ fileId: res.fileId, partCount: res.partCount, alreadyUploaded: 0 });
	}

	/** Learns from the server which parts exist and gets fresh URLs for the missing ones. */
	private async syncWithServer(): Promise<void> {
		const res = await this.api.getUploadUrls(this.fileId!);
		if (Math.ceil(this.file.size / res.partSize) !== res.partCount) {
			throw new Error('This file does not match the interrupted upload (different size).');
		}
		this.uploadId = res.uploadId;
		this.partSize = res.partSize;
		this.partCount = res.partCount;
		this.etags.clear();
		for (const cp of res.completedParts) {
			// a part of the wrong length is not trusted and will be sent again
			if (cp.size === partLength(cp.partNumber, res.partSize, this.file.size))
				this.etags.set(cp.partNumber, cp.etag);
		}
		this.urls = new Map(res.parts.map((p) => [p.partNumber, p.url]));
		// parts that were rejected as wrong still need a URL
		const missing = [...Array(res.partCount).keys()]
			.map((i) => i + 1)
			.filter((n) => !this.etags.has(n) && !this.urls.has(n));
		if (missing.length > 0) await this.refreshUrls(missing);
		this.cb.onPlan?.({
			fileId: res.fileId,
			partCount: res.partCount,
			alreadyUploaded: this.etags.size
		});
	}

	private async refreshUrls(parts: number[]): Promise<void> {
		const res = await this.api.getUploadUrls(this.fileId!, parts);
		for (const p of res.parts) this.urls.set(p.partNumber, p.url);
	}

	private async uploadPart(n: number, signal: AbortSignal): Promise<void> {
		const put = this.opt.putPart ?? putPartXhr;
		const wait = this.opt.sleep ?? sleep;
		const retries = this.opt.retries ?? 3;
		const backoff = this.opt.backoffMs ?? 500;
		const offset = (n - 1) * this.partSize;
		const blob = this.file.slice(offset, offset + partLength(n, this.partSize, this.file.size));
		let refreshed = false;

		for (let attempt = 0; ; attempt++) {
			this.inflight.set(n, 0);
			try {
				const etag = await put(this.urls.get(n)!, blob, {
					signal,
					onProgress: (loaded) => {
						this.inflight.set(n, loaded);
						this.emit(false);
					}
				});
				this.inflight.delete(n);
				this.etags.set(n, etag);
				this.emit(true);
				return;
			} catch (e) {
				this.inflight.delete(n); // the bytes of a failed attempt do not count
				if (isAbort(e) || signal.aborted) throw e;
				if (e instanceof HttpError && e.status === 403 && !refreshed) {
					refreshed = true; // the URL expired: get a new one, once
					await this.refreshUrls([n]);
					continue;
				}
				if (e instanceof HttpError && !e.retryable) throw e;
				if (attempt >= retries) throw e;
				await wait(backoff * 2 ** attempt, signal);
			}
		}
	}

	private emit(force: boolean): void {
		const now = (this.opt.now ?? Date.now)();
		if (!force && now - this.lastEmit < 100) return; // progress events can be very frequent
		this.lastEmit = now;

		let bytesDone = 0;
		for (const n of this.etags.keys()) bytesDone += partLength(n, this.partSize, this.file.size);
		for (const loaded of this.inflight.values()) bytesDone += loaded;
		bytesDone = Math.min(bytesDone, this.file.size);

		this.meter.add(now, bytesDone);
		this.cb.onProgress?.({
			bytesDone,
			totalBytes: this.file.size,
			partsDone: this.etags.size,
			partCount: this.partCount,
			bytesPerSecond: this.meter.bytesPerSecond()
		});
	}
}

/** True for errors after which the user should start a new upload instead of retrying. */
export function isFinalUploadError(e: unknown): boolean {
	return (
		e instanceof ApiError &&
		(e.status === 404 || e.code === 'INVALID_STATE' || e.code === 'FILE_TOO_LARGE')
	);
}
