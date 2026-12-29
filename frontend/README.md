# Web page

One SvelteKit page (`src/routes/+page.svelte`, Svelte 5 runes, TypeScript, Tailwind) and the
utility files it uses (`src/lib/`). Nothing else is needed from this folder: copy the files
into your SvelteKit project, keeping the folder structure.

| File | What it does |
|---|---|
| `src/routes/+page.svelte` | The page: API address, drag and drop, upload queue with progress, file list, download, delete |
| `src/lib/api.ts` | Calls to the REST API, error handling, retries |
| `src/lib/uploader.ts` | Resumable multipart upload: parallel parts, retries, expired URLs, resume |
| `src/lib/download.ts` | Waits until a file is ready (restore), then starts the browser download |
| `src/lib/storage.ts` | Remembers the API address and interrupted uploads in localStorage |
| `src/lib/format.ts`, `status.ts`, `speed.ts`, `async.ts` | Sizes and times, status badges, transfer speed, cancellable waiting |
| `src/lib/config.ts`, `types.ts` | Limits and the API types |
| `*.test.ts`, `src/lib/test-utils.ts` | Tests (optional, see below); not part of the app |

## Using it

1. Copy `src/lib/*` and `src/routes/+page.svelte` into your project.
2. Start the dev server (`npm run dev`) on **http://localhost:5173**. The API and the bucket CORS
   rules only allow that origin. For another port, change `allowed_origin` in
   `infra/variables.tf` and the `allowed_origins` line in `infra/storage.tf`, then `make deploy`.
3. Paste the API address into the field at the top of the page:
   `terraform -chdir=infra output -raw api_url`. It is remembered in the browser. The address
   contains an id that changes after every `make reset`.
   Optional default: `echo "VITE_API_URL=$(terraform -chdir=infra output -raw api_url)" > .env.local`.

The imports are relative (`../lib/...`), so the page works with `$lib` projects and with the
newer `#lib` scaffold alike.

## Tailwind

Written for Tailwind 4 (`@import 'tailwindcss';` in your `app.css`). Some classes live in
`src/lib/status.ts`; Tailwind 4 finds them automatically. With Tailwind 3 make sure `content`
contains `./src/**/*.{html,js,svelte,ts}`.

## Tests: `npm run test`

The tests cover the uploader (retries, expired URLs, resume, abort, the
timeout of the final step), the API client, formatting, storage and the whole page in a simulated
browser (connect, list, upload, download, delete).
