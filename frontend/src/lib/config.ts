/** Largest file the API accepts: 50 GiB. */
export const MAX_FILE_SIZE = 50 * 1024 ** 3;

/** How many files are uploaded at the same time; the others wait in a queue. */
export const MAX_PARALLEL_FILES = 2;

/** How many parts of one file are sent at the same time. */
export const PARTS_IN_PARALLEL = 4;

/** API address from the build environment (frontend/.env.local: VITE_API_URL=...). Can be changed in the page. */
export const DEFAULT_API_URL: string = import.meta.env.VITE_API_URL ?? '';
