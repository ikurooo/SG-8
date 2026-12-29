<script lang="ts">
	import { onMount } from 'svelte';
	import { HttpApi, describeError } from '../lib/api';
	import { isAbort } from '../lib/async';
	import { DEFAULT_API_URL, MAX_FILE_SIZE, MAX_PARALLEL_FILES } from '../lib/config';
	import { triggerBrowserDownload, waitForDownloadUrl } from '../lib/download';
	import { eta, formatDate, formatSize, formatSpeed, percent, savingPercent } from '../lib/format';
	import { canDownload, isMoving, statusInfo } from '../lib/status';
	import {
		fingerprintOf,
		forgetUpload,
		loadApiUrl,
		recallUpload,
		rememberUpload,
		sameFile,
		saveApiUrl
	} from '../lib/storage';
	import type { FileInfo } from '../lib/types';
	import { UploadSession, isFinalUploadError } from '../lib/uploader';

	// ---- state -------------------------------------------------------------------

	type UploadState =
		'queued' | 'preparing' | 'uploading' | 'completing' | 'done' | 'error' | 'cancelled';

	interface UploadItem {
		key: number;
		name: string;
		size: number;
		state: UploadState;
		fileId?: string;
		bytesDone: number;
		partsDone: number;
		partCount: number;
		alreadyUploaded: number;
		speed: number;
		error?: string;
		/** True when retrying cannot help (the upload is gone on the server). */
		final: boolean;
		session: UploadSession;
		controller?: AbortController;
	}

	const RUNNING: UploadState[] = ['preparing', 'uploading', 'completing'];

	let apiUrl = $state('');
	let apiInput = $state('');
	const api = $derived(apiUrl ? new HttpApi(apiUrl) : null);

	let files = $state<FileInfo[]>([]);
	let loading = $state(false);
	let listError = $state('');
	let notice = $state<{ kind: 'error' | 'info'; text: string } | null>(null);

	let uploads = $state<UploadItem[]>([]);
	let rowBusy = $state<Record<string, string>>({});
	let confirmingDelete = $state<string | null>(null);
	let dragging = $state(false);

	let pickInput: HTMLInputElement | undefined = $state();
	let resumeInput: HTMLInputElement | undefined = $state();
	let resumeTarget: FileInfo | null = null;

	const sessionIds = $derived(
		new Set(uploads.filter((u) => u.fileId && u.state !== 'done').map((u) => u.fileId!))
	);
	const pollFast = $derived(
		files.some((f) => isMoving(f.status)) ||
			uploads.some((u) => u.state !== 'done' && u.state !== 'error' && u.state !== 'cancelled')
	);
	const stats = $derived.by(() => {
		let total = 0;
		let compressedBase = 0;
		let saved = 0;
		for (const f of files) {
			total += f.size;
			if (f.compressedSize) {
				compressedBase += f.size;
				saved += f.size - f.compressedSize;
			}
		}
		return {
			count: files.length,
			total,
			saved,
			savedPct: compressedBase > 0 ? (saved / compressedBase) * 100 : null
		};
	});

	// ---- connecting and refreshing ------------------------------------------------

	onMount(() => {
		apiUrl = loadApiUrl() || DEFAULT_API_URL;
		apiInput = apiUrl;
	});

	function connect() {
		const url = apiInput.trim().replace(/\/+$/, '');
		try {
			new URL(url);
		} catch {
			notice = {
				kind: 'error',
				text: 'That is not a valid address. It should start with http:// and look like the output of "terraform output api_url".'
			};
			return;
		}
		saveApiUrl(url);
		files = [];
		listError = '';
		notice = null;
		apiUrl = url;
	}

	let refreshing = false;
	async function refresh() {
		if (!api || refreshing) return;
		refreshing = true;
		try {
			files = await api.listFiles();
			listError = '';
		} catch (e) {
			listError = describeError(e);
		} finally {
			refreshing = false;
			loading = false;
		}
	}

	// load once whenever the API address changes
	$effect(() => {
		if (!api) return;
		loading = true;
		void refresh();
	});

	// keep the list fresh: quickly while something is changing, slowly otherwise
	$effect(() => {
		if (!api) return;
		const id = setInterval(() => void refresh(), pollFast ? 2000 : 10000);
		return () => clearInterval(id);
	});

	// ---- uploading ----------------------------------------------------------------

	let seq = 0;
	const findUpload = (key: number) => uploads.find((u) => u.key === key);

	function addFiles(list: FileList | File[]) {
		if (!api) {
			notice = { kind: 'error', text: 'Set the API address first.' };
			return;
		}
		for (const file of Array.from(list)) {
			if (file.size === 0) {
				notice = {
					kind: 'error',
					text: `${file.name} is empty (or a folder) and cannot be uploaded.`
				};
			} else if (file.size > MAX_FILE_SIZE) {
				notice = {
					kind: 'error',
					text: `${file.name} is ${formatSize(file.size)}; the limit is ${formatSize(MAX_FILE_SIZE)}.`
				};
			} else {
				enqueue(file);
			}
		}
	}

	function enqueue(file: File, resumeFileId?: string) {
		const key = ++seq;
		const session = new UploadSession(
			api!,
			file,
			{
				onPlan: (plan) => {
					const item = findUpload(key);
					if (!item) return;
					item.fileId = plan.fileId;
					item.partCount = plan.partCount;
					item.alreadyUploaded = plan.alreadyUploaded;
					item.partsDone = plan.alreadyUploaded;
					rememberUpload(plan.fileId, fingerprintOf(file)); // makes resuming after a reload possible
					void refresh();
				},
				onPhase: (phase) => {
					const item = findUpload(key);
					if (item && item.state !== 'done') item.state = phase;
				},
				onProgress: (p) => {
					const item = findUpload(key);
					if (!item) return;
					item.bytesDone = p.bytesDone;
					item.partsDone = p.partsDone;
					item.speed = p.bytesPerSecond;
				}
			},
			{ resumeFileId }
		);
		uploads.push({
			key,
			name: file.name,
			size: file.size,
			state: 'queued',
			fileId: resumeFileId,
			bytesDone: 0,
			partsDone: 0,
			partCount: 0,
			alreadyUploaded: 0,
			speed: 0,
			final: false,
			session
		});
		pump();
	}

	/** Starts queued uploads while fewer than MAX_PARALLEL_FILES are running. */
	function pump() {
		let free = MAX_PARALLEL_FILES - uploads.filter((u) => RUNNING.includes(u.state)).length;
		for (const item of uploads) {
			if (free <= 0) break;
			if (item.state === 'queued') {
				free--;
				void startUpload(item.key);
			}
		}
	}

	async function startUpload(key: number) {
		const item = findUpload(key);
		if (!item) return;
		const controller = new AbortController();
		item.state = 'preparing'; // set before the first await, so pump() counts it
		item.error = undefined;
		item.controller = controller;
		try {
			await item.session.run(controller.signal);
			item.state = 'done';
			item.bytesDone = item.size;
			if (item.fileId) forgetUpload(item.fileId);
			setTimeout(() => (uploads = uploads.filter((u) => u.key !== key)), 6000);
		} catch (e) {
			if (isAbort(e)) {
				item.state = 'cancelled';
			} else {
				item.state = 'error';
				item.error = describeError(e);
				item.final = isFinalUploadError(e);
				if (item.final && item.fileId) forgetUpload(item.fileId);
			}
		} finally {
			item.controller = undefined;
			pump();
			void refresh();
		}
	}

	function cancelUpload(item: UploadItem) {
		if (item.state === 'queued') dismissUpload(item.key);
		else item.controller?.abort();
	}

	function retryUpload(item: UploadItem) {
		item.state = 'queued';
		item.error = undefined;
		pump();
	}

	function dismissUpload(key: number) {
		uploads = uploads.filter((u) => u.key !== key);
	}

	/** An upload from an earlier visit: the user picks the same file again. */
	function askResume(f: FileInfo) {
		resumeTarget = f;
		resumeInput?.click();
	}

	function onResumePicked(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		const file = input.files?.[0];
		input.value = '';
		const target = resumeTarget;
		resumeTarget = null;
		if (!file || !target || !api) return;

		const remembered = recallUpload(target.fileId);
		const same = remembered
			? sameFile(remembered, fingerprintOf(file))
			: file.name === target.fileName && file.size === target.size;
		if (!same) {
			notice = {
				kind: 'error',
				text: `That is not the file of this upload. Pick the original: ${target.fileName} (${formatSize(target.size)}).`
			};
			return;
		}
		notice = null;
		enqueue(file, target.fileId);
	}

	// ---- downloading --------------------------------------------------------------

	const downloads = new Map<string, AbortController>();

	async function download(f: FileInfo) {
		if (!api || rowBusy[f.fileId]) return;
		const controller = new AbortController();
		downloads.set(f.fileId, controller);
		rowBusy[f.fileId] = 'Preparing download…';
		try {
			const link = await waitForDownloadUrl(api, f.fileId, {
				signal: controller.signal,
				onStatus: (status) => {
					rowBusy[f.fileId] =
						status === 'RESTORING'
							? 'Restoring the file…'
							: status === 'COMPRESSING'
								? 'Waiting for compression…'
								: 'Preparing download…';
					void refresh();
				}
			});
			triggerBrowserDownload(link.url, f.fileName);
		} catch (e) {
			if (!isAbort(e)) notice = { kind: 'error', text: `${f.fileName}: ${describeError(e)}` };
		} finally {
			delete rowBusy[f.fileId];
			downloads.delete(f.fileId);
			void refresh();
		}
	}

	// ---- deleting -----------------------------------------------------------------

	let confirmTimer: ReturnType<typeof setTimeout> | undefined;

	function askDelete(f: FileInfo) {
		confirmingDelete = f.fileId;
		clearTimeout(confirmTimer);
		confirmTimer = setTimeout(() => (confirmingDelete = null), 4000);
	}

	async function remove(f: FileInfo) {
		if (!api) return;
		confirmingDelete = null;
		rowBusy[f.fileId] = 'Deleting…';
		for (const u of uploads.filter((u) => u.fileId === f.fileId)) {
			u.controller?.abort(); // stop sending parts of a file that is about to disappear
			dismissUpload(u.key);
		}
		try {
			await api.deleteFile(f.fileId);
			forgetUpload(f.fileId);
			files = files.filter((x) => x.fileId !== f.fileId);
		} catch (e) {
			notice = { kind: 'error', text: `Could not delete ${f.fileName}: ${describeError(e)}` };
		} finally {
			delete rowBusy[f.fileId];
			void refresh();
		}
	}

	// ---- drag and drop ------------------------------------------------------------

	function onDrop(e: DragEvent) {
		e.preventDefault();
		dragging = false;
		if (e.dataTransfer?.files?.length) addFiles(e.dataTransfer.files);
	}

	function onPick(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		if (input.files) addFiles(input.files);
		input.value = '';
	}

	function uploadLine(u: UploadItem): string {
		switch (u.state) {
			case 'queued':
				return 'Waiting for a free slot…';
			case 'preparing':
				return 'Preparing…';
			case 'uploading': {
				const parts = [
					`${percent(u.bytesDone, u.size).toFixed(0)} %`,
					`${formatSize(u.bytesDone)} of ${formatSize(u.size)}`
				];
				const speed = formatSpeed(u.speed);
				if (speed) parts.push(speed);
				const left = eta(u.size, u.bytesDone, u.speed);
				if (left) parts.push(`${left} left`);
				parts.push(`part ${u.partsDone}/${u.partCount}`);
				if (u.alreadyUploaded > 0)
					parts.push(`resumed, ${u.alreadyUploaded} parts were already there`);
				return parts.join(' · ');
			}
			case 'completing':
				return 'Finishing… (the server assembles the file; this can take a while for large files)';
			case 'done':
				return 'Uploaded.';
			case 'cancelled':
				return 'Cancelled. You can continue it later.';
			case 'error':
				return u.error ?? 'Failed';
		}
	}
</script>

<svelte:head>
	<title>Filestore</title>
</svelte:head>

<div class="min-h-screen bg-slate-50 text-slate-900">
	<main class="mx-auto max-w-5xl space-y-6 px-4 py-8">
		<!-- header -->
		<header class="flex flex-col gap-4 sm:flex-row sm:items-end sm:justify-between">
			<div>
				<h1 class="text-2xl font-semibold tracking-tight">Filestore</h1>
				<p class="text-sm text-slate-500">
					Files are compressed in the background after the upload.
				</p>
			</div>
			<form
				class="flex items-center gap-2"
				onsubmit={(e) => {
					e.preventDefault();
					connect();
				}}
			>
				<label class="sr-only" for="api">API address</label>
				<input
					id="api"
					type="url"
					bind:value={apiInput}
					placeholder="http://localhost:4566/restapis/…/dev/_user_request_"
					class="w-72 rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm shadow-sm focus:border-indigo-500 focus:ring-1 focus:ring-indigo-500 focus:outline-none"
				/>
				<button
					type="submit"
					class="rounded-md bg-slate-800 px-3 py-1.5 text-sm font-medium text-white hover:bg-slate-700"
				>
					Connect
				</button>
			</form>
		</header>

		{#if notice}
			<div
				role="alert"
				class="flex items-start justify-between gap-4 rounded-md px-4 py-3 text-sm ring-1 {notice.kind ===
				'error'
					? 'bg-red-50 text-red-800 ring-red-200'
					: 'bg-sky-50 text-sky-800 ring-sky-200'}"
			>
				<span>{notice.text}</span>
				<button class="shrink-0 font-medium underline" onclick={() => (notice = null)}>
					Dismiss
				</button>
			</div>
		{/if}

		{#if !api}
			<section class="rounded-lg bg-white p-6 text-sm shadow-sm ring-1 ring-slate-200">
				<h2 class="mb-2 font-medium">Enter the API address to begin</h2>
				<p class="text-slate-600">
					Run <code class="rounded bg-slate-100 px-1.5 py-0.5">
						terraform -chdir=infra output -raw api_url
					</code> and paste the result above. The address contains an id that changes every time LocalStack
					is reset.
				</p>
			</section>
		{:else}
			<!-- upload area -->
			<section aria-label="Upload">
				<div
					role="presentation"
					ondragover={(e) => {
						e.preventDefault();
						dragging = true;
					}}
					ondragleave={() => (dragging = false)}
					ondrop={onDrop}
					class="flex flex-col items-center justify-center rounded-lg border-2 border-dashed px-6 py-10 text-center transition-colors {dragging
						? 'border-indigo-500 bg-indigo-50'
						: 'border-slate-300 bg-white'}"
				>
					<p class="text-sm text-slate-600">Drop files here, or</p>
					<button
						type="button"
						class="mt-3 rounded-md bg-indigo-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-indigo-500"
						onclick={() => pickInput?.click()}
					>
						Choose files
					</button>
					<p class="mt-3 text-xs text-slate-400">
						Up to {formatSize(MAX_FILE_SIZE)} per file. Uploads can be resumed.
					</p>
					<input
						bind:this={pickInput}
						type="file"
						multiple
						class="sr-only"
						aria-label="Choose files"
						onchange={onPick}
					/>
					<input
						bind:this={resumeInput}
						type="file"
						class="sr-only"
						aria-label="Choose the file to resume"
						onchange={onResumePicked}
					/>
				</div>

				{#if uploads.length > 0}
					<ul class="mt-4 space-y-3">
						{#each uploads as u (u.key)}
							<li class="rounded-lg bg-white p-4 shadow-sm ring-1 ring-slate-200">
								<div class="flex items-center justify-between gap-4">
									<span class="truncate text-sm font-medium" title={u.name}>{u.name}</span>
									<span class="flex shrink-0 gap-3 text-sm">
										{#if (u.state === 'error' && !u.final) || u.state === 'cancelled'}
											<button
												class="font-medium text-indigo-600 hover:underline"
												onclick={() => retryUpload(u)}
											>
												{u.state === 'cancelled' ? 'Continue' : 'Retry'}
											</button>
										{/if}
										{#if u.state === 'error' || u.state === 'cancelled' || u.state === 'done'}
											<button
												class="text-slate-500 hover:underline"
												onclick={() => dismissUpload(u.key)}
											>
												Dismiss
											</button>
										{:else}
											<button
												class="text-slate-500 hover:underline"
												onclick={() => cancelUpload(u)}
											>
												Cancel
											</button>
										{/if}
									</span>
								</div>
								<div
									class="mt-2 h-2 overflow-hidden rounded-full bg-slate-200"
									role="progressbar"
									aria-label="Upload progress of {u.name}"
									aria-valuemin="0"
									aria-valuemax="100"
									aria-valuenow={Math.round(percent(u.bytesDone, u.size))}
								>
									<div
										class="h-full rounded-full transition-[width] duration-200 {u.state === 'error'
											? 'bg-red-500'
											: u.state === 'done'
												? 'bg-emerald-500'
												: 'bg-indigo-500'}"
										style="width: {percent(u.bytesDone, u.size)}%"
									></div>
								</div>
								<p class="mt-2 text-xs {u.state === 'error' ? 'text-red-700' : 'text-slate-500'}">
									{uploadLine(u)}
								</p>
							</li>
						{/each}
					</ul>
				{/if}
			</section>

			<!-- file list -->
			<section class="rounded-lg bg-white shadow-sm ring-1 ring-slate-200" aria-label="Files">
				<div
					class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-4 py-3"
				>
					<h2 class="text-sm font-medium">
						Files
						{#if stats.count > 0}
							<span class="font-normal text-slate-500">
								· {stats.count} · {formatSize(stats.total)}
								{#if stats.savedPct !== null}
									· <span class="text-emerald-600">
										{formatSize(stats.saved)} saved by compression ({stats.savedPct.toFixed(0)} %)
									</span>
								{/if}
							</span>
						{/if}
					</h2>
					<button class="text-sm text-indigo-600 hover:underline" onclick={() => void refresh()}>
						Refresh
					</button>
				</div>

				{#if listError}
					<p
						role="alert"
						class="m-4 rounded-md bg-red-50 px-3 py-2 text-sm text-red-800 ring-1 ring-red-200"
					>
						Could not load the files: {listError}
					</p>
				{/if}

				{#if loading && files.length === 0 && !listError}
					<p class="p-6 text-sm text-slate-500">Loading…</p>
				{:else if files.length === 0 && !listError}
					<p class="p-6 text-sm text-slate-500">No files yet. Drop a file above to get started.</p>
				{:else if files.length > 0}
					<div class="overflow-x-auto">
						<table class="w-full text-left text-sm">
							<thead class="text-xs tracking-wide text-slate-500 uppercase">
								<tr>
									<th class="px-4 py-2 font-medium">Name</th>
									<th class="px-4 py-2 font-medium">Size</th>
									<th class="px-4 py-2 font-medium">Stored</th>
									<th class="px-4 py-2 font-medium">Status</th>
									<th class="px-4 py-2 text-right font-medium">
										<span class="sr-only">Actions</span>
									</th>
								</tr>
							</thead>
							<tbody>
								{#each files as f (f.fileId)}
									<tr class="border-t border-slate-100 align-top">
										<td class="px-4 py-3">
											<div class="max-w-xs truncate font-medium" title={f.fileName}>
												{f.fileName}
											</div>
											<div class="text-xs text-slate-500">{formatDate(f.createdAt)}</div>
										</td>
										<td class="px-4 py-3 whitespace-nowrap">{formatSize(f.size)}</td>
										<td class="px-4 py-3 whitespace-nowrap">
											{#if f.compressedSize}
												{formatSize(f.compressedSize)}
												{#if savingPercent(f.size, f.compressedSize) !== null}<span
														class="text-emerald-600"
													>
														(−{savingPercent(f.size, f.compressedSize)?.toFixed(0)} %)
													</span>{/if}
											{:else}
												<span class="text-slate-400">–</span>
											{/if}
										</td>
										<td class="px-4 py-3">
											<span
												class="inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 {statusInfo(
													f.status
												).classes}"
											>
												{#if isMoving(f.status)}<span
														class="size-1.5 animate-pulse rounded-full bg-current"
													></span>{/if}
												{statusInfo(f.status).label}
											</span>
											{#if f.failureReason}
												<div class="mt-1 max-w-xs text-xs text-red-700">{f.failureReason}</div>
											{/if}
										</td>
										<td class="px-4 py-3 text-right whitespace-nowrap">
											{#if rowBusy[f.fileId]}
												<span class="inline-flex items-center gap-2 text-xs text-slate-500">
													<span
														class="size-3.5 animate-spin rounded-full border-2 border-slate-300 border-t-indigo-500"
													></span>
													{rowBusy[f.fileId]}
													{#if downloads.has(f.fileId)}
														<button
															class="text-indigo-600 hover:underline"
															onclick={() => downloads.get(f.fileId)?.abort()}
														>
															Cancel
														</button>
													{/if}
												</span>
											{:else}
												<span class="inline-flex items-center gap-3">
													{#if f.status === 'UPLOADING' && !sessionIds.has(f.fileId)}
														<button
															class="font-medium text-indigo-600 hover:underline"
															title="Pick the same file again to continue the upload"
															onclick={() => askResume(f)}
														>
															Resume
														</button>
													{/if}
													{#if canDownload(f.status)}
														<button
															class="font-medium text-indigo-600 hover:underline"
															onclick={() => void download(f)}
														>
															Download
														</button>
													{/if}
													{#if confirmingDelete === f.fileId}
														<button
															class="font-medium text-red-600 hover:underline"
															onclick={() => void remove(f)}
														>
															Really delete?
														</button>
													{:else}
														<button
															class="text-slate-500 hover:text-red-600 hover:underline"
															onclick={() => askDelete(f)}
														>
															Delete
														</button>
													{/if}
												</span>
											{/if}
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</section>
		{/if}
	</main>
</div>
