import { describe, expect, it } from 'vitest';
import { ApiError } from './api';
import { isAbort } from './async';
import { FakeApi, MiB, apiError, fakePut, makeFile, serverError } from './test-utils';
import {
	HttpError,
	UploadSession,
	partLength,
	type UploadPhase,
	type UploadProgress
} from './uploader';

const noWait = async () => {};

function session(
	api: FakeApi,
	file: File,
	put: ReturnType<typeof fakePut>['put'],
	extra: Record<string, unknown> = {}
) {
	const phases: UploadPhase[] = [];
	const progress: UploadProgress[] = [];
	const plans: { fileId: string; partCount: number; alreadyUploaded: number }[] = [];
	const s = new UploadSession(
		api,
		file,
		{
			onPhase: (p) => phases.push(p),
			onProgress: (p) => progress.push(p),
			onPlan: (p) => plans.push(p)
		},
		{
			putPart: put,
			sleep: noWait,
			backoffMs: 1,
			now: (() => {
				let t = 0;
				return () => (t += 200);
			})(),
			...extra
		}
	);
	return { s, phases, progress, plans };
}

describe('partLength', () => {
	it('is the part size except for the last part', () => {
		expect(partLength(1, 10, 25)).toBe(10);
		expect(partLength(2, 10, 25)).toBe(10);
		expect(partLength(3, 10, 25)).toBe(5);
		expect(partLength(1, 10, 3)).toBe(3);
		expect(partLength(1, 10, 10)).toBe(10);
	});
});

describe('UploadSession', () => {
	it('uploads all parts and completes with the parts in order', async () => {
		const api = new FakeApi();
		const { put, log } = fakePut(api);
		const { s, phases, progress, plans } = session(api, makeFile(2 * MiB + 500), put);

		const info = await s.run(new AbortController().signal);

		expect(info.status).toBe('UPLOADED');
		expect(api.calls).toEqual(['create', 'complete']);
		expect(log.puts.sort()).toEqual([1, 2, 3]);
		expect(api.completed?.map((p) => p.partNumber)).toEqual([1, 2, 3]);
		expect(plans).toEqual([{ fileId: 'f1', partCount: 3, alreadyUploaded: 0 }]);
		expect(phases).toEqual(['preparing', 'uploading', 'completing']);
		const last = progress[progress.length - 1];
		expect(last.bytesDone).toBe(2 * MiB + 500);
		expect(last.partsDone).toBe(3);
		expect(progress.every((p) => p.bytesDone <= p.totalBytes)).toBe(true);
	});

	it('never runs more parts at the same time than allowed', async () => {
		const api = new FakeApi();
		const { put, log } = fakePut(api);
		const { s } = session(api, makeFile(9 * MiB), put, { parallel: 3 });
		await s.run(new AbortController().signal);
		expect(log.puts).toHaveLength(9);
		expect(log.maxActive).toBeLessThanOrEqual(3);
	});

	it('retries a failing part with growing waits', async () => {
		const api = new FakeApi();
		const { put, log } = fakePut(api, {
			failures: new Map([[2, { times: 2, error: serverError() }]])
		});
		const waits: number[] = [];
		const { s } = session(api, makeFile(3 * MiB), put, {
			sleep: async (ms: number) => void waits.push(ms),
			backoffMs: 500
		});

		await s.run(new AbortController().signal);

		expect(log.puts.filter((n) => n === 2)).toHaveLength(3); // two failures, then success
		expect(waits).toEqual([500, 1000]);
	});

	it('does not count the bytes of a failed attempt', async () => {
		const api = new FakeApi();
		const { put } = fakePut(api, { failures: new Map([[1, { times: 1, error: serverError() }]]) });
		const { s, progress } = session(api, makeFile(MiB), put);
		await s.run(new AbortController().signal);
		expect(progress.every((p) => p.bytesDone <= MiB)).toBe(true);
		expect(progress[progress.length - 1].bytesDone).toBe(MiB);
	});

	it('asks for a new URL once when the old one is rejected with 403', async () => {
		const api = new FakeApi();
		const { put } = fakePut(api, { expireFirstUrls: true });
		const { s } = session(api, makeFile(2 * MiB), put);

		await s.run(new AbortController().signal);

		expect(api.calls.filter((c) => c.startsWith('urls:'))).toHaveLength(2); // one refresh per part
		expect(api.calls.at(-1)).toBe('complete');
	});

	it('gives up on errors that retrying cannot fix', async () => {
		const api = new FakeApi();
		const fatal = new HttpError(200, 'The browser cannot read the ETag header', false);
		const { put, log } = fakePut(api, { failures: new Map([[1, { times: 99, error: fatal }]]) });
		const { s } = session(api, makeFile(MiB), put);
		await expect(s.run(new AbortController().signal)).rejects.toBe(fatal);
		expect(log.puts).toHaveLength(1);
	});

	it('reports the real failure after the retries are used up, and can be run again', async () => {
		const api = new FakeApi();
		const failures = new Map([[3, { times: 99, error: serverError() }]]);
		const { put, log } = fakePut(api, { failures });
		const { s } = session(api, makeFile(4 * MiB), put, { parallel: 1, retries: 1 });

		await expect(s.run(new AbortController().signal)).rejects.toBeInstanceOf(HttpError);
		expect(s.fileId).toBe('f1');
		expect(api.calls).not.toContain('complete');

		failures.get(3)!.times = 0; // the problem goes away
		const before = log.puts.length;
		await s.run(new AbortController().signal);

		expect(api.calls.filter((c) => c === 'create')).toHaveLength(1); // no second upload was created
		expect(log.puts.slice(before).sort()).toEqual([3, 4]); // parts 1 and 2 were not sent again
		expect(api.completed?.map((p) => p.partNumber)).toEqual([1, 2, 3, 4]);
	});

	it('goes straight to completing when only the final step failed (large files time out there)', async () => {
		const api = new FakeApi();
		api.completeError = apiError(504, 'HTTP_504', 'Endpoint request timed out');
		const { put, log } = fakePut(api);
		const { s } = session(api, makeFile(2 * MiB), put);

		await expect(s.run(new AbortController().signal)).rejects.toBeInstanceOf(ApiError);
		expect(s.allPartsUploaded).toBe(true);

		api.completeError = null;
		const callsBefore = api.calls.length;
		const putsBefore = log.puts.length;
		await s.run(new AbortController().signal);

		expect(api.calls.slice(callsBefore)).toEqual(['complete']); // no /urls call, nothing re-sent
		expect(log.puts).toHaveLength(putsBefore);
	});

	it('stops when aborted, keeps what is done and continues later', async () => {
		const api = new FakeApi();
		let hang = true;
		const { put } = fakePut(api, { hang: (n) => hang && n === 2 });
		const { s } = session(api, makeFile(3 * MiB), put, { parallel: 1 });
		const controller = new AbortController();

		const running = s.run(controller.signal);
		await new Promise((r) => setTimeout(r, 20));
		controller.abort();
		const error = await running.catch((e) => e);

		expect(isAbort(error)).toBe(true);
		expect(api.calls).not.toContain('complete');
		expect(api.stored.has(1)).toBe(true);

		hang = false;
		await s.run(new AbortController().signal);
		expect(api.completed?.map((p) => p.partNumber)).toEqual([1, 2, 3]);
	});

	it('resumes an upload from an earlier visit', async () => {
		const api = new FakeApi();
		await api.createUpload({ fileName: 'data.bin', fileSize: 3 * MiB });
		api.stored.set(1, { etag: '"old-1"', size: MiB });
		api.calls.length = 0;
		const { put, log } = fakePut(api);
		const { s, plans } = session(api, makeFile(3 * MiB), put, { resumeFileId: 'f1' });

		await s.run(new AbortController().signal);

		expect(api.calls).toEqual(['urls', 'complete']); // nothing is created
		expect(log.puts.sort()).toEqual([2, 3]);
		expect(plans[0].alreadyUploaded).toBe(1);
		expect(api.completed?.[0]).toEqual({ partNumber: 1, etag: '"old-1"' });
	});

	it('refuses to resume with a file of another size', async () => {
		const api = new FakeApi();
		await api.createUpload({ fileName: 'data.bin', fileSize: 3 * MiB });
		const { put, log } = fakePut(api);
		const { s } = session(api, makeFile(7 * MiB), put, { resumeFileId: 'f1' });
		await expect(s.run(new AbortController().signal)).rejects.toThrow(/does not match/);
		expect(log.puts).toHaveLength(0);
	});

	it('sends a finished part again when its stored size is wrong', async () => {
		const api = new FakeApi();
		await api.createUpload({ fileName: 'data.bin', fileSize: 2 * MiB });
		api.stored.set(1, { etag: '"bad"', size: MiB - 1 }); // truncated
		const { put, log } = fakePut(api);
		const { s } = session(api, makeFile(2 * MiB), put, { resumeFileId: 'f1' });

		await s.run(new AbortController().signal);

		expect(log.puts.sort()).toEqual([1, 2]);
		expect(api.completed?.[0].etag).not.toBe('"bad"');
	});
});
