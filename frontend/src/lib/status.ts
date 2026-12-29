import type { FileStatus } from './types';

interface StatusInfo {
	label: string;
	/** Tailwind classes for the badge. */
	classes: string;
	/** True while the status is expected to change by itself soon. */
	moving: boolean;
}

export const STATUS_INFO: Record<FileStatus, StatusInfo> = {
	UPLOADING: {
		label: 'Uploading',
		classes: 'bg-slate-100 text-slate-700 ring-slate-300',
		moving: false
	},
	UPLOADED: { label: 'Uploaded', classes: 'bg-sky-50 text-sky-700 ring-sky-200', moving: true },
	COMPRESSING: {
		label: 'Compressing',
		classes: 'bg-amber-50 text-amber-800 ring-amber-200',
		moving: true
	},
	COMPRESSED: {
		label: 'Compressed',
		classes: 'bg-emerald-50 text-emerald-700 ring-emerald-200',
		moving: false
	},
	STORED_RAW: {
		label: 'Stored as is',
		classes: 'bg-zinc-100 text-zinc-700 ring-zinc-300',
		moving: false
	},
	FAILED: {
		label: 'Compression failed',
		classes: 'bg-red-50 text-red-700 ring-red-200',
		moving: false
	},
	RESTORING: {
		label: 'Restoring',
		classes: 'bg-amber-50 text-amber-800 ring-amber-200',
		moving: true
	},
	RESTORED: { label: 'Restored', classes: 'bg-teal-50 text-teal-700 ring-teal-200', moving: false },
	DELETING: { label: 'Deleting', classes: 'bg-red-50 text-red-700 ring-red-200', moving: true }
};

export function statusInfo(status: string): StatusInfo {
	return (
		STATUS_INFO[status as FileStatus] ?? {
			label: status,
			classes: 'bg-slate-100 text-slate-700 ring-slate-300',
			moving: false
		}
	);
}

/** Statuses for which a download can be requested (a compressed file is restored first). */
export function canDownload(status: FileStatus): boolean {
	return status !== 'UPLOADING' && status !== 'DELETING';
}

/** Statuses that make the file list refresh faster. */
export function isMoving(status: FileStatus): boolean {
	return statusInfo(status).moving;
}
