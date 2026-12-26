// Small helpers around localStorage. They never throw: a browser that blocks
// storage just loses the convenience (remembered API address, resumable uploads).

const API_KEY = 'filestore.apiUrl';
const UPLOADS_KEY = 'filestore.uploads';

function read(key: string): string | null {
	try {
		return typeof localStorage === 'undefined' ? null : localStorage.getItem(key);
	} catch {
		return null;
	}
}

function write(key: string, value: string | null): void {
	try {
		if (typeof localStorage === 'undefined') return;
		if (value === null) localStorage.removeItem(key);
		else localStorage.setItem(key, value);
	} catch {
		/* storage is full or blocked; nothing sensible to do */
	}
}

export function loadApiUrl(): string {
	return read(API_KEY) ?? '';
}

export function saveApiUrl(url: string): void {
	write(API_KEY, url || null);
}

/**
 * What identifies a local file. After a page reload the browser cannot reopen a
 * file by itself, so the user picks it again and it is only accepted when these
 * three values are identical to those of the interrupted upload.
 */
export interface Fingerprint {
	name: string;
	size: number;
	lastModified: number;
}

export function fingerprintOf(file: {
	name: string;
	size: number;
	lastModified: number;
}): Fingerprint {
	return { name: file.name, size: file.size, lastModified: file.lastModified };
}

export function sameFile(a: Fingerprint, b: Fingerprint): boolean {
	return a.name === b.name && a.size === b.size && a.lastModified === b.lastModified;
}

type Store = Record<string, Fingerprint>;

function loadStore(): Store {
	try {
		const parsed: unknown = JSON.parse(read(UPLOADS_KEY) ?? '{}');
		return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? (parsed as Store) : {};
	} catch {
		return {};
	}
}

export function rememberUpload(fileId: string, fp: Fingerprint): void {
	const store = loadStore();
	store[fileId] = fp;
	write(UPLOADS_KEY, JSON.stringify(store));
}

export function forgetUpload(fileId: string): void {
	const store = loadStore();
	if (!(fileId in store)) return;
	delete store[fileId];
	write(UPLOADS_KEY, JSON.stringify(store));
}

export function recallUpload(fileId: string): Fingerprint | null {
	return loadStore()[fileId] ?? null;
}
