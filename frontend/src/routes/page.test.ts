// @vitest-environment jsdom
//
// Mounts the whole page in a simulated browser with a fake API and a fake
// XMLHttpRequest, and clicks through connect, upload, download and delete.
import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { FileInfo } from '../lib/types';
import Page from './+page.svelte';

const API = 'http://api.test/dev';
const MiB = 1024 * 1024;

interface Server {
	files: FileInfo[];
	requests: string[];
	downloadAnswers: number;
	failList: boolean;
}

let server: Server;
let app: Record<string, unknown> | undefined;

function info(partial: Partial<FileInfo>): FileInfo {
	return {
		fileId: 'x',
		fileName: 'x',
		size: 1,
		status: 'UPLOADED',
		createdAt: '2026-12-12T10:00:00Z',
		updatedAt: '2026-12-12T10:00:00Z',
		...partial
	};
}

function json(status: number, body?: unknown) {
	return new Response(body === undefined ? null : JSON.stringify(body), { status });
}

/** The API, in a few lines. */
async function fakeFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
	const url = String(input).replace(API, '');
	const method = init?.method ?? 'GET';
	server.requests.push(`${method} ${url}`);
	const body = init?.body ? JSON.parse(String(init.body)) : {};

	if (server.failList) throw new TypeError('failed to fetch');
	if (method === 'GET' && url === '/files') return json(200, { files: server.files });

	if (method === 'POST' && url === '/uploads') {
		const count = Math.ceil(body.fileSize / MiB);
		server.files.unshift(
			info({ fileId: 'f1', fileName: body.fileName, size: body.fileSize, status: 'UPLOADING' })
		);
		return json(201, {
			fileId: 'f1',
			uploadId: 'up1',
			partSize: MiB,
			partCount: count,
			urlExpiresAt: '',
			parts: Array.from({ length: count }, (_, i) => ({
				partNumber: i + 1,
				url: `https://s3.test/f1/${i + 1}`
			}))
		});
	}
	if (method === 'POST' && url === '/uploads/f1/complete') {
		server.files = server.files.map((f) => (f.fileId === 'f1' ? { ...f, status: 'UPLOADED' } : f));
		return json(
			200,
			server.files.find((f) => f.fileId === 'f1')
		);
	}
	if (method === 'GET' && url.endsWith('/download')) {
		server.downloadAnswers++;
		if (server.downloadAnswers === 1)
			return json(202, { fileId: 'a', status: 'RESTORING', retryAfterSeconds: 1 });
		return json(200, { fileId: 'a', status: 'RESTORED', url: 'https://s3.test/download/a' });
	}
	if (method === 'DELETE' && url.startsWith('/files/')) {
		const id = decodeURIComponent(url.slice('/files/'.length));
		server.files = server.files.filter((f) => f.fileId !== id);
		return json(204);
	}
	return json(404, { error: { code: 'NOT_FOUND', message: `no route ${method} ${url}` } });
}

/** Just enough of XMLHttpRequest for the part uploads. */
class FakeXHR {
	upload: { onprogress: ((e: { loaded: number }) => void) | null } = { onprogress: null };
	status = 0;
	onload: (() => void) | null = null;
	onerror: (() => void) | null = null;
	onabort: (() => void) | null = null;
	ontimeout: (() => void) | null = null;
	private url = '';
	open(_method: string, url: string) {
		this.url = url;
	}
	send(body: Blob) {
		server.requests.push(`PUT ${this.url}`);
		setTimeout(() => {
			this.upload.onprogress?.({ loaded: body.size });
			this.status = 200;
			this.onload?.();
		}, 5);
	}
	abort() {
		this.onabort?.();
	}
	getResponseHeader(name: string) {
		return name === 'ETag' ? `"etag-${this.url.split('/').pop()}"` : null;
	}
}

const text = () => document.body.textContent ?? '';
const button = (label: string) =>
	[...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === label) as
		HTMLButtonElement | undefined;
const waitFor = (fn: () => void, timeout = 4000) => vi.waitFor(fn, { timeout, interval: 10 });

async function connect() {
	const input = document.querySelector('#api') as HTMLInputElement;
	input.value = API;
	input.dispatchEvent(new Event('input', { bubbles: true }));
	flushSync();
	document
		.querySelector('form')!
		.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
	flushSync();
}

function choose(...files: File[]) {
	const input = document.querySelector('input[aria-label="Choose files"]') as HTMLInputElement;
	Object.defineProperty(input, 'files', { value: files, configurable: true });
	input.dispatchEvent(new Event('change', { bubbles: true }));
	flushSync();
}

beforeEach(() => {
	server = { files: [], requests: [], downloadAnswers: 0, failList: false };
	localStorage.clear();
	vi.stubGlobal('fetch', fakeFetch);
	vi.stubGlobal('XMLHttpRequest', FakeXHR);
	document.body.innerHTML = '';
	app = mount(Page, { target: document.body });
	flushSync();
});

afterEach(() => {
	if (app) void unmount(app);
	app = undefined;
	vi.unstubAllGlobals();
	vi.restoreAllMocks();
});

describe('the page', () => {
	it('asks for the API address first, then shows an empty list', async () => {
		expect(text()).toContain('Enter the API address to begin');
		await connect();
		await waitFor(() => expect(text()).toContain('No files yet'));
		expect(localStorage.getItem('filestore.apiUrl')).toBe(API);
	});

	it('rejects an address that is not a URL', async () => {
		const input = document.querySelector('#api') as HTMLInputElement;
		input.value = 'not a url';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		flushSync();
		document
			.querySelector('form')!
			.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
		flushSync();
		expect(text()).toContain('not a valid address');
		expect(server.requests).toHaveLength(0);
	});

	it('remembers the address after a reload', async () => {
		localStorage.setItem('filestore.apiUrl', API);
		void unmount(app!);
		document.body.innerHTML = '';
		app = mount(Page, { target: document.body });
		flushSync();
		await waitFor(() => expect(text()).toContain('No files yet'));
	});

	it('explains when the API cannot be reached', async () => {
		server.failList = true;
		await connect();
		await waitFor(() => expect(text()).toContain('Cannot reach the API at http://api.test/dev'));
	});

	it('lists files with status, sizes and the saving of compression', async () => {
		server.files = [
			info({
				fileId: 'a',
				fileName: 'report.csv',
				size: 3 * MiB,
				status: 'COMPRESSED',
				compressedSize: MiB
			}),
			info({ fileId: 'b', fileName: 'movie.mp4', size: 5 * MiB, status: 'STORED_RAW' }),
			info({
				fileId: 'c',
				fileName: 'broken.zip',
				size: MiB,
				status: 'FAILED',
				failureReason: 'chunk 3 failed'
			}),
			info({ fileId: 'd', fileName: 'half.bin', size: 2 * MiB, status: 'UPLOADING' })
		];
		await connect();
		await waitFor(() => expect(text()).toContain('report.csv'));
		expect(text()).toContain('Compressed');
		expect(text()).toContain('(−67 %)');
		expect(text()).toContain('Stored as is');
		expect(text()).toContain('chunk 3 failed');
		expect(text()).toContain('2.0 MiB saved by compression');
		// an interrupted upload can be resumed but not downloaded
		const row = [...document.querySelectorAll('tr')].find((r) =>
			r.textContent?.includes('half.bin')
		)!;
		expect(row.textContent).toContain('Resume');
		expect(row.textContent).not.toContain('Download');
	});

	it('uploads a file in parts, shows it as done and lists it', async () => {
		await connect();
		await waitFor(() => expect(text()).toContain('No files yet'));

		choose(new File([new Uint8Array(2 * MiB + 10)], 'data.bin'));
		expect(text()).toContain('data.bin');

		await waitFor(() => expect(text()).toContain('Uploaded.'));
		expect(server.requests).toContain('POST /uploads');
		expect(server.requests.filter((r) => r.startsWith('PUT https://s3.test/f1/'))).toHaveLength(3);
		expect(server.requests).toContain('POST /uploads/f1/complete');
		await waitFor(() => expect(document.querySelector('table')?.textContent).toContain('data.bin'));
		expect(document.querySelector('table')?.textContent).toContain('Uploaded');
		expect(localStorage.getItem('filestore.uploads') ?? '{}').not.toContain('f1'); // nothing left to resume
	});

	it('refuses empty and oversized files without calling the API', async () => {
		await connect();
		await waitFor(() => expect(text()).toContain('No files yet'));
		const before = server.requests.length;

		choose(new File([], 'empty.txt'));
		expect(text()).toContain('empty.txt is empty');

		const huge = new File([new Uint8Array(1)], 'huge.iso');
		Object.defineProperty(huge, 'size', { value: 60 * 1024 ** 3 });
		choose(huge);
		expect(text()).toContain('the limit is 50.0 GiB');
		expect(server.requests.slice(before).filter((r) => r.startsWith('POST'))).toEqual([]);
	});

	it('waits while a file is prepared, then starts the browser download', async () => {
		server.files = [
			info({
				fileId: 'a',
				fileName: 'report.csv',
				size: MiB,
				status: 'COMPRESSED',
				compressedSize: 1000
			})
		];
		const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
			this: HTMLAnchorElement
		) {
			expect(this.href).toBe('https://s3.test/download/a');
			expect(this.download).toBe('report.csv');
		});
		await connect();
		await waitFor(() => expect(text()).toContain('report.csv'));

		button('Download')!.click();
		flushSync();
		await waitFor(() => expect(text()).toContain('Preparing download…'));
		await waitFor(() => expect(click).toHaveBeenCalledTimes(1), 5000);
		expect(server.downloadAnswers).toBe(2); // one "not yet", then the link
		await waitFor(() => expect(text()).not.toContain('Preparing download…'));
	});

	it('deletes only after a second click', async () => {
		server.files = [info({ fileId: 'a', fileName: 'report.csv', size: MiB, status: 'COMPRESSED' })];
		await connect();
		await waitFor(() => expect(text()).toContain('report.csv'));

		button('Delete')!.click();
		flushSync();
		expect(server.requests).not.toContain('DELETE /files/a');
		expect(text()).toContain('Really delete?');

		button('Really delete?')!.click();
		flushSync();
		await waitFor(() => expect(server.requests).toContain('DELETE /files/a'));
		await waitFor(() => expect(text()).toContain('No files yet'));
	});
});
