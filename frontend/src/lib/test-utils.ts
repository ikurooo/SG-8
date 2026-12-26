// Fakes for the tests. Not used by the app.
import type { Api } from './api';
import { ApiError } from './api';
import { abortError } from './async';
import type {
	CompletePart,
	CreateUploadRequest,
	CreateUploadResponse,
	DownloadResponse,
	FileInfo,
	UploadUrlsResponse
} from './types';
import { HttpError, type PutPart } from './uploader';

export const MiB = 1024 * 1024;

export function makeFile(size: number, name = 'data.bin'): File {
	return new File([new Uint8Array(size)], name, { lastModified: 1_700_000_000_000 });
}

/** An in-memory stand-in for the API, with the same rules as the real one. */
export class FakeApi implements Api {
	partSize = MiB;
	calls: string[] = [];
	/** partNumber -> size of the parts the "server" holds */
	stored = new Map<number, { etag: string; size: number }>();
	completeError: Error | null = null;
	completed: CompletePart[] | null = null;

	private fileSize = 0;

	private partCount() {
		return Math.ceil(this.fileSize / this.partSize);
	}
	private url(n: number, v: number) {
		return `https://s3.test/f1/${n}?v=${v}`;
	}

	async createUpload(req: CreateUploadRequest): Promise<CreateUploadResponse> {
		this.calls.push('create');
		this.fileSize = req.fileSize;
		const count = this.partCount();
		return {
			fileId: 'f1',
			uploadId: 'up1',
			partSize: this.partSize,
			partCount: count,
			urlExpiresAt: '',
			parts: Array.from({ length: count }, (_, i) => ({
				partNumber: i + 1,
				url: this.url(i + 1, 1)
			}))
		};
	}

	async getUploadUrls(fileId: string, partNumbers?: number[]): Promise<UploadUrlsResponse> {
		this.calls.push(partNumbers ? `urls:${partNumbers.join(',')}` : 'urls');
		const count = this.partCount();
		const wanted =
			partNumbers ??
			Array.from({ length: count }, (_, i) => i + 1).filter((n) => !this.stored.has(n));
		return {
			fileId,
			uploadId: 'up1',
			partSize: this.partSize,
			partCount: count,
			completedParts: [...this.stored.entries()]
				.sort((a, b) => a[0] - b[0])
				.map(([partNumber, p]) => ({ partNumber, ...p })),
			urlExpiresAt: '',
			parts: wanted.map((n) => ({ partNumber: n, url: this.url(n, 2) }))
		};
	}

	async completeUpload(fileId: string, uploadId: string, parts: CompletePart[]): Promise<FileInfo> {
		this.calls.push('complete');
		if (this.completeError) throw this.completeError;
		this.completed = parts;
		return {
			fileId,
			fileName: 'data.bin',
			size: this.fileSize,
			status: 'UPLOADED',
			createdAt: '',
			updatedAt: ''
		};
	}

	async listFiles(): Promise<FileInfo[]> {
		throw new Error('not needed');
	}
	async getDownload(): Promise<DownloadResponse> {
		throw new Error('not needed');
	}
	async deleteFile(): Promise<void> {
		throw new Error('not needed');
	}
}

export interface PutBehavior {
	/** How often an upload of this part fails before it succeeds, with this error. */
	failures?: Map<number, { times: number; error: Error }>;
	/** URLs with v=1 are answered with 403, like expired pre-signed URLs. */
	expireFirstUrls?: boolean;
	/** Make an upload wait until the signal is aborted. */
	hang?: (n: number) => boolean;
}

/** A fake PutPart that "stores" parts in the FakeApi and records what happened. */
export function fakePut(api: FakeApi, behavior: PutBehavior = {}) {
	const log = { puts: [] as number[], active: 0, maxActive: 0 };
	const put: PutPart = async (url, body, { signal, onProgress }) => {
		const n = Number(new URL(url).pathname.split('/').pop());
		const v = Number(new URL(url).searchParams.get('v'));
		log.puts.push(n);
		log.active++;
		log.maxActive = Math.max(log.maxActive, log.active);
		try {
			onProgress(Math.floor(body.size / 2));
			await Promise.resolve();
			if (behavior.hang?.(n)) {
				await new Promise<void>((_, reject) =>
					signal.addEventListener('abort', () => reject(abortError()), { once: true })
				);
			}
			if (signal.aborted) throw abortError();
			if (behavior.expireFirstUrls && v === 1) throw new HttpError(403, 'expired');
			const failure = behavior.failures?.get(n);
			if (failure && failure.times > 0) {
				failure.times--;
				throw failure.error;
			}
			onProgress(body.size);
			const etag = `"etag-${n}-${body.size}"`;
			api.stored.set(n, { etag, size: body.size });
			return etag;
		} finally {
			log.active--;
		}
	};
	return { put, log };
}

export const serverError = () => new HttpError(500, 'Uploading a part failed (HTTP 500)');
export const apiError = (status: number, code: string, message = code) =>
	new ApiError(status, code, message);
