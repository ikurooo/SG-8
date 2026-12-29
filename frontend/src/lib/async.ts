/** An error that means "the user or the code cancelled this", not "something broke". */
export function abortError(): DOMException {
	return new DOMException('Aborted', 'AbortError');
}

export function isAbort(e: unknown): boolean {
	return e instanceof DOMException && e.name === 'AbortError';
}

/** Waits for ms milliseconds; rejects with an abort error as soon as the signal fires. */
export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
	return new Promise((resolve, reject) => {
		if (signal?.aborted) return reject(abortError());
		const timer = setTimeout(() => {
			signal?.removeEventListener('abort', onAbort);
			resolve();
		}, ms);
		const onAbort = () => {
			clearTimeout(timer);
			reject(abortError());
		};
		signal?.addEventListener('abort', onAbort, { once: true });
	});
}

/**
 * Runs fn for every item with at most `limit` running at the same time. The first
 * failure stops the others (their signal is aborted) and is thrown after they
 * have settled. If the outer signal is aborted, an abort error is thrown.
 */
export async function runPool<T>(
	items: T[],
	limit: number,
	fn: (item: T, signal: AbortSignal) => Promise<void>,
	outer: AbortSignal
): Promise<void> {
	const inner = new AbortController();
	const forward = () => inner.abort();
	if (outer.aborted) inner.abort();
	else outer.addEventListener('abort', forward, { once: true });

	let next = 0;
	let failed = false;
	let failure: unknown;

	const worker = async () => {
		while (!failed && !inner.signal.aborted) {
			const index = next++;
			if (index >= items.length) return;
			try {
				await fn(items[index], inner.signal);
			} catch (e) {
				// an abort caused by an earlier failure is not the real reason
				if (!failed && !(isAbort(e) && inner.signal.aborted)) {
					failed = true;
					failure = e;
				}
				inner.abort();
			}
		}
	};
	try {
		await Promise.all(Array.from({ length: Math.min(Math.max(limit, 1), items.length) }, worker));
	} finally {
		outer.removeEventListener('abort', forward);
	}
	if (failed) throw failure;
	if (outer.aborted) throw abortError();
}
