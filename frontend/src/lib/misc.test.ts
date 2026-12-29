import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { ApiError, HttpApi, NetworkError, describeError } from './api';
import { abortError, isAbort, runPool, sleep } from './async';
import { waitForDownloadUrl } from './download';
import {
	eta,
	formatDate,
	formatDuration,
	formatSize,
	formatSpeed,
	percent,
	savingPercent
} from './format';
import { SpeedMeter } from './speed';
import { canDownload, isMoving, statusInfo } from './status';
import {
	fingerprintOf,
	forgetUpload,
	loadApiUrl,
	recallUpload,
	rememberUpload,
	sameFile,
	saveApiUrl
} from './storage';
import type { DownloadResponse } from './types';
import { FakeApi } from './test-utils';

describe('format', () => {
	it('formats sizes like the command line tool', () => {
		expect(formatSize(0)).toBe('0 B');
		expect(formatSize(1023)).toBe('1023 B');
		expect(formatSize(1024)).toBe('1.0 KiB');
		expect(formatSize(64 * 1024 ** 2)).toBe('64.0 MiB');
		expect(formatSize(1.5 * 1024 ** 3)).toBe('1.5 GiB');
		expect(formatSize(50 * 1024 ** 3)).toBe('50.0 GiB');
		expect(formatSize(NaN)).toBe('–');
	});
	it('formats speed in decimal MB/s and hides unknown speeds', () => {
		expect(formatSpeed(275_200_000)).toBe('275.2 MB/s');
		expect(formatSpeed(0)).toBe('');
	});
	it('formats durations', () => {
		expect(formatDuration(45)).toBe('45 s');
		expect(formatDuration(185)).toBe('3 min 05 s');
		expect(formatDuration(3720)).toBe('1 h 02 min');
		expect(formatDuration(-1)).toBe('');
	});
	it('estimates the remaining time only when the speed is known', () => {
		expect(eta(1000, 0, 0)).toBe('');
		expect(eta(1000, 1000, 10)).toBe('');
		expect(eta(1000, 500, 10)).toBe('50 s');
	});
	it('computes the saving of compression', () => {
		expect(savingPercent(100, 30)).toBe(70);
		expect(savingPercent(100, undefined)).toBeNull();
		expect(savingPercent(100, 120)).toBe(0);
	});
	it('keeps percentages in range and tolerates bad dates', () => {
		expect(percent(5, 10)).toBe(50);
		expect(percent(20, 10)).toBe(100);
		expect(percent(1, 0)).toBe(0);
		expect(formatDate('not a date')).toBe('not a date');
	});
});

describe('SpeedMeter', () => {
	it('measures bytes per second over its window', () => {
		const m = new SpeedMeter(5000);
		expect(m.bytesPerSecond()).toBe(0);
		m.add(0, 0);
		m.add(1000, 10_000_000);
		expect(m.bytesPerSecond()).toBe(10_000_000);
		m.add(2000, 30_000_000);
		expect(m.bytesPerSecond()).toBe(15_000_000);
	});
	it('forgets old samples and never goes negative', () => {
		const m = new SpeedMeter(1000);
		m.add(0, 0);
		m.add(500, 100);
		m.add(5000, 1000);
		m.add(5500, 1100);
		expect(m.bytesPerSecond()).toBeLessThan(1000);
		m.add(6000, 0); // a retried part makes the total drop
		expect(m.bytesPerSecond()).toBe(0);
	});
});

describe('async helpers', () => {
	it('runPool respects the limit and runs everything', async () => {
		let active = 0;
		let max = 0;
		const done: number[] = [];
		await runPool(
			[1, 2, 3, 4, 5, 6],
			2,
			async (n) => {
				active++;
				max = Math.max(max, active);
				await new Promise((r) => setTimeout(r, 5));
				active--;
				done.push(n);
			},
			new AbortController().signal
		);
		expect(max).toBe(2);
		expect(done.sort()).toEqual([1, 2, 3, 4, 5, 6]);
	});
	it('runPool throws the first real failure and stops the others', async () => {
		const started: number[] = [];
		const boom = new Error('boom');
		const result = runPool(
			[1, 2, 3, 4, 5],
			2,
			async (n, signal) => {
				started.push(n);
				if (n === 1) throw boom;
				await sleep(1000, signal); // is cut short by the failure
			},
			new AbortController().signal
		);
		await expect(result).rejects.toBe(boom);
		expect(started.length).toBeLessThan(5);
	});
	it('runPool throws an abort error when the outer signal fires', async () => {
		const c = new AbortController();
		const result = runPool([1, 2], 2, (_n, signal) => sleep(1000, signal), c.signal);
		c.abort();
		const e = await result.catch((x) => x);
		expect(isAbort(e)).toBe(true);
	});
	it('sleep can be cancelled', async () => {
		const c = new AbortController();
		const p = sleep(10_000, c.signal);
		c.abort();
		await expect(p).rejects.toSatisfy(isAbort);
		await expect(sleep(1, c.signal)).rejects.toSatisfy(isAbort);
		expect(isAbort(abortError())).toBe(true);
		expect(isAbort(new Error('x'))).toBe(false);
	});
});

describe('status', () => {
	it('knows which statuses allow a download and which are moving', () => {
		expect(canDownload('UPLOADED')).toBe(true);
		expect(canDownload('COMPRESSED')).toBe(true);
		expect(canDownload('COMPRESSING')).toBe(true);
		expect(canDownload('UPLOADING')).toBe(false);
		expect(canDownload('DELETING')).toBe(false);
		expect(isMoving('COMPRESSING')).toBe(true);
		expect(isMoving('RESTORING')).toBe(true);
		expect(isMoving('COMPRESSED')).toBe(false);
		expect(statusInfo('SOMETHING_NEW').label).toBe('SOMETHING_NEW');
	});
});

describe('storage', () => {
	const data = new Map<string, string>();
	beforeEach(() => {
		data.clear();
		(globalThis as any).localStorage = {
			getItem: (k: string) => data.get(k) ?? null,
			setItem: (k: string, v: string) => void data.set(k, v),
			removeItem: (k: string) => void data.delete(k)
		};
	});
	afterEach(() => {
		delete (globalThis as any).localStorage;
	});

	it('remembers the API address', () => {
		expect(loadApiUrl()).toBe('');
		saveApiUrl('http://x');
		expect(loadApiUrl()).toBe('http://x');
		saveApiUrl('');
		expect(loadApiUrl()).toBe('');
	});
	it('remembers and forgets interrupted uploads', () => {
		const fp = fingerprintOf({ name: 'a.bin', size: 5, lastModified: 7 });
		rememberUpload('f1', fp);
		expect(recallUpload('f1')).toEqual(fp);
		expect(recallUpload('other')).toBeNull();
		forgetUpload('f1');
		expect(recallUpload('f1')).toBeNull();
	});
	it('compares files by name, size and modification time', () => {
		const a = { name: 'a', size: 1, lastModified: 1 };
		expect(sameFile(a, { ...a })).toBe(true);
		expect(sameFile(a, { ...a, lastModified: 2 })).toBe(false);
		expect(sameFile(a, { ...a, size: 2 })).toBe(false);
		expect(sameFile(a, { ...a, name: 'b' })).toBe(false);
	});
	it('survives broken or blocked storage', () => {
		data.set('filestore.uploads', '{not json');
		expect(recallUpload('f1')).toBeNull();
		data.set('filestore.uploads', '[1,2]');
		expect(recallUpload('f1')).toBeNull();
		(globalThis as any).localStorage = {
			getItem: () => {
				throw new Error('blocked');
			},
			setItem: () => {
				throw new Error('blocked');
			},
			removeItem: () => {
				throw new Error('blocked');
			}
		};
		expect(loadApiUrl()).toBe('');
		expect(() => saveApiUrl('x')).not.toThrow();
		expect(() => rememberUpload('f', { name: 'a', size: 1, lastModified: 1 })).not.toThrow();
	});
});

describe('HttpApi', () => {
	const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
	const noWait = async () => {};

	it('lists files and trims the trailing slash of the address', async () => {
		const seen: string[] = [];
		const api = new HttpApi(
			'http://api.test/dev/',
			async (url) => {
				seen.push(String(url));
				return json(200, { files: [{ fileId: 'a' }] });
			},
			noWait
		);
		expect(await api.listFiles()).toEqual([{ fileId: 'a' }]);
		expect(seen).toEqual(['http://api.test/dev/files']);
	});

	it('sends JSON, omits the body when there are no part numbers, and encodes ids', async () => {
		const calls: { url: string; init?: RequestInit }[] = [];
		const api = new HttpApi(
			'http://api.test',
			async (url, init) => {
				calls.push({ url: String(url), init });
				return json(200, {});
			},
			noWait
		);
		await api.getUploadUrls('a/b');
		await api.getUploadUrls('f1', [2, 3]);
		await api.createUpload({ fileName: 'x', fileSize: 1 });
		expect(calls[0].url).toBe('http://api.test/uploads/a%2Fb/urls');
		expect(calls[0].init?.body).toBeUndefined();
		expect(JSON.parse(String(calls[1].init?.body))).toEqual({ partNumbers: [2, 3] });
		expect((calls[2].init?.headers as Record<string, string>)['Content-Type']).toBe(
			'application/json'
		);
	});

	it('turns error answers into ApiError, also API Gateway’s own', async () => {
		const own = new HttpApi(
			'http://x',
			async () => json(409, { error: { code: 'INVALID_STATE', message: 'file is DELETING' } }),
			noWait
		);
		await expect(own.getDownload('f')).rejects.toMatchObject({
			status: 409,
			code: 'INVALID_STATE',
			message: 'file is DELETING'
		});

		const gateway = new HttpApi(
			'http://x',
			async () => json(504, { message: 'Endpoint request timed out' }),
			noWait
		);
		const e = await gateway.completeUpload('f', 'u', []).catch((x) => x);
		expect(e).toBeInstanceOf(ApiError);
		expect(e).toMatchObject({ status: 504, code: 'HTTP_504' });
		expect(describeError(e)).toMatch(/too long/);
	});

	it('retries network errors and 502/503, but not deliberate UNAVAILABLE answers', async () => {
		let n = 0;
		const flaky = new HttpApi(
			'http://x',
			async () => {
				n++;
				if (n === 1) throw new TypeError('failed to fetch');
				if (n === 2) return json(503, { message: 'busy' });
				return json(200, { files: [] });
			},
			noWait
		);
		expect(await flaky.listFiles()).toEqual([]);
		expect(n).toBe(3);

		let calls = 0;
		const unavailable = new HttpApi(
			'http://x',
			async () => {
				calls++;
				return json(503, { error: { code: 'UNAVAILABLE', message: 'no restore workflow' } });
			},
			noWait
		);
		await expect(unavailable.getDownload('f')).rejects.toMatchObject({ code: 'UNAVAILABLE' });
		expect(calls).toBe(1);
		expect(describeError(new ApiError(503, 'UNAVAILABLE', 'x'))).toMatch(/cannot be restored yet/);
	});

	it('reports an unreachable API in plain words and does not retry creating uploads', async () => {
		let n = 0;
		const down = new HttpApi(
			'http://api.test',
			async () => {
				n++;
				throw new TypeError('failed to fetch');
			},
			noWait
		);
		await expect(down.listFiles()).rejects.toBeInstanceOf(NetworkError);
		expect(n).toBe(3); // 1 + 2 retries
		n = 0;
		await expect(down.createUpload({ fileName: 'x', fileSize: 1 })).rejects.toThrow(
			/Cannot reach the API at http:\/\/api.test/
		);
		expect(n).toBe(1);
	});

	it('accepts an empty 204 answer', async () => {
		const api = new HttpApi('http://x', async () => new Response(null, { status: 204 }), noWait);
		await expect(api.deleteFile('f')).resolves.toBeUndefined();
	});
});

describe('waitForDownloadUrl', () => {
	function apiAnswering(...answers: DownloadResponse[]) {
		const api = new FakeApi();
		let i = 0;
		api.getDownload = async () => answers[Math.min(i++, answers.length - 1)];
		return { api, calls: () => i };
	}

	it('returns at once when the link is ready', async () => {
		const { api, calls } = apiAnswering({ fileId: 'f', status: 'UPLOADED', url: 'http://s3/x' });
		const res = await waitForDownloadUrl(api, 'f');
		expect(res.url).toBe('http://s3/x');
		expect(calls()).toBe(1);
	});

	it('polls while the file is prepared and reports the status', async () => {
		const { api, calls } = apiAnswering(
			{ fileId: 'f', status: 'COMPRESSING', retryAfterSeconds: 3 },
			{ fileId: 'f', status: 'RESTORING', retryAfterSeconds: 3 },
			{ fileId: 'f', status: 'RESTORED', url: 'http://s3/y' }
		);
		const waits: number[] = [];
		const statuses: string[] = [];
		const res = await waitForDownloadUrl(api, 'f', {
			sleep: async (ms) => void waits.push(ms),
			onStatus: (s) => statuses.push(s)
		});
		expect(res.url).toBe('http://s3/y');
		expect(calls()).toBe(3);
		expect(waits).toEqual([3000, 3000]);
		expect(statuses).toEqual(['COMPRESSING', 'RESTORING']);
	});

	it('gives up after the timeout', async () => {
		const { api } = apiAnswering({ fileId: 'f', status: 'RESTORING', retryAfterSeconds: 1 });
		let t = 0;
		await expect(
			waitForDownloadUrl(api, 'f', {
				timeoutMs: 5000,
				now: () => (t += 2000),
				sleep: async () => {}
			})
		).rejects.toThrow(/not ready in time/);
	});

	it('stops when aborted', async () => {
		const { api } = apiAnswering({ fileId: 'f', status: 'RESTORING', retryAfterSeconds: 1 });
		const c = new AbortController();
		c.abort();
		await expect(waitForDownloadUrl(api, 'f', { signal: c.signal })).rejects.toSatisfy(isAbort);
	});
});
