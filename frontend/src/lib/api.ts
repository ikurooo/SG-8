import { sleep } from './async';
import type {
	CompletePart,
	CreateUploadRequest,
	CreateUploadResponse,
	DownloadResponse,
	FileInfo,
	UploadUrlsResponse
} from './types';

/** The API answered with an error. */
export class ApiError extends Error {
	constructor(
		readonly status: number,
		readonly code: string,
		message: string
	) {
		super(message);
		this.name = 'ApiError';
	}
}

/** The API could not be reached at all (wrong address, LocalStack not running, CORS). */
export class NetworkError extends Error {
	constructor(message: string) {
		super(message);
		this.name = 'NetworkError';
	}
}

/** The calls the page needs. The uploader and the tests depend on this interface only. */
export interface Api {
	listFiles(): Promise<FileInfo[]>;
	createUpload(req: CreateUploadRequest): Promise<CreateUploadResponse>;
	getUploadUrls(fileId: string, partNumbers?: number[]): Promise<UploadUrlsResponse>;
	completeUpload(fileId: string, uploadId: string, parts: CompletePart[]): Promise<FileInfo>;
	getDownload(fileId: string): Promise<DownloadResponse>;
	deleteFile(fileId: string): Promise<void>;
}

interface RequestOptions {
	body?: unknown;
	/** Extra attempts after a network error or a 502/503. */
	retries?: number;
}

export class HttpApi implements Api {
	readonly baseUrl: string;

	constructor(
		baseUrl: string,
		private fetchFn: typeof fetch = (input, init) => fetch(input, init),
		private wait: (ms: number) => Promise<void> = (ms) => sleep(ms)
	) {
		this.baseUrl = baseUrl.trim().replace(/\/+$/, '');
	}

	async listFiles(): Promise<FileInfo[]> {
		const out = await this.request<{ files: FileInfo[] }>('GET', '/files', { retries: 2 });
		return out.files;
	}

	createUpload(req: CreateUploadRequest): Promise<CreateUploadResponse> {
		// not retried: a repeated call would leave an unused upload behind
		return this.request<CreateUploadResponse>('POST', '/uploads', { body: req });
	}

	getUploadUrls(fileId: string, partNumbers?: number[]): Promise<UploadUrlsResponse> {
		return this.request<UploadUrlsResponse>('POST', `/uploads/${encodeURIComponent(fileId)}/urls`, {
			body: partNumbers && partNumbers.length > 0 ? { partNumbers } : undefined,
			retries: 2
		});
	}

	completeUpload(fileId: string, uploadId: string, parts: CompletePart[]): Promise<FileInfo> {
		// safe to repeat: the server answers the same for an upload that is already complete
		return this.request<FileInfo>('POST', `/uploads/${encodeURIComponent(fileId)}/complete`, {
			body: { uploadId, parts },
			retries: 1
		});
	}

	getDownload(fileId: string): Promise<DownloadResponse> {
		return this.request<DownloadResponse>('GET', `/files/${encodeURIComponent(fileId)}/download`, {
			retries: 2
		});
	}

	async deleteFile(fileId: string): Promise<void> {
		await this.request<void>('DELETE', `/files/${encodeURIComponent(fileId)}`);
	}

	private async request<T>(method: string, path: string, opt: RequestOptions = {}): Promise<T> {
		const url = this.baseUrl + path;
		const init: RequestInit = { method };
		if (opt.body !== undefined) {
			init.headers = { 'Content-Type': 'application/json' };
			init.body = JSON.stringify(opt.body);
		}
		const retries = opt.retries ?? 0;

		for (let attempt = 0; ; attempt++) {
			let res: Response;
			try {
				res = await this.fetchFn(url, init);
			} catch {
				if (attempt < retries) {
					await this.wait(300 * 2 ** attempt);
					continue;
				}
				throw new NetworkError(
					`Cannot reach the API at ${this.baseUrl}. Check the address and that LocalStack is running.`
				);
			}

			const text = await res.text();
			if (res.ok) return (text ? JSON.parse(text) : undefined) as T;

			const err = toApiError(res.status, text);
			// 502/503 are worth another try; "UNAVAILABLE" is a deliberate answer and not
			if (
				(res.status === 502 || res.status === 503) &&
				err.code !== 'UNAVAILABLE' &&
				attempt < retries
			) {
				await this.wait(300 * 2 ** attempt);
				continue;
			}
			throw err;
		}
	}
}

function toApiError(status: number, body: string): ApiError {
	try {
		const parsed = JSON.parse(body);
		if (parsed?.error?.code)
			return new ApiError(status, parsed.error.code, parsed.error.message ?? parsed.error.code);
		if (typeof parsed?.message === 'string')
			return new ApiError(status, `HTTP_${status}`, parsed.message); // API Gateway's own errors
	} catch {
		/* not JSON */
	}
	return new ApiError(status, `HTTP_${status}`, body.trim().slice(0, 200) || `HTTP ${status}`);
}

/** A message for the user, whatever went wrong. */
export function describeError(e: unknown): string {
	if (e instanceof ApiError) {
		if (e.status === 504)
			return 'The server took too long to answer. Large files can need a moment; try again.';
		if (e.code === 'UNAVAILABLE')
			return 'This file is compressed and cannot be restored yet: the restore service is not available.';
		return e.message;
	}
	if (e instanceof Error) return e.message;
	return String(e);
}
