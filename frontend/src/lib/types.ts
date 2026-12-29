// Types of the API (see openapi.yaml in the repository root).

export type FileStatus =
	| 'UPLOADING'
	| 'UPLOADED'
	| 'COMPRESSING'
	| 'COMPRESSED'
	| 'STORED_RAW'
	| 'FAILED'
	| 'RESTORING'
	| 'RESTORED'
	| 'DELETING';

export interface FileInfo {
	fileId: string;
	fileName: string;
	size: number;
	mimeType?: string;
	status: FileStatus;
	compressedSize?: number;
	restoreExpiresAt?: string;
	failureReason?: string;
	createdAt: string;
	updatedAt: string;
}

export interface CreateUploadRequest {
	fileName: string;
	fileSize: number;
	mimeType?: string;
}

export interface PartUrl {
	partNumber: number;
	url: string;
}

export interface CreateUploadResponse {
	fileId: string;
	uploadId: string;
	partSize: number;
	partCount: number;
	urlExpiresAt: string;
	parts: PartUrl[];
}

export interface CompletedPart {
	partNumber: number;
	etag: string;
	size: number;
}

export interface UploadUrlsResponse {
	fileId: string;
	uploadId: string;
	partSize: number;
	partCount: number;
	completedParts: CompletedPart[];
	urlExpiresAt: string;
	parts: PartUrl[];
}

export interface CompletePart {
	partNumber: number;
	etag: string;
}

export interface DownloadResponse {
	fileId: string;
	status: FileStatus;
	/** Present when the file is ready. */
	url?: string;
	urlExpiresAt?: string;
	/** Present while the file is being prepared. */
	retryAfterSeconds?: number;
}
