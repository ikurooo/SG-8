# `files` record and state machine

DynamoDB table `files`, partition key `fileId` (String). One item per file. Single source of truth for file state.

## Attributes

Timestamps are ISO 8601 UTC strings (`2026-12-12T10:15:30Z`). Sizes are bytes (Number).

| Attribute | Type | Written by | When | Notes |
|---|---|---|---|---|
| `fileId` | S | upload handler | `POST /uploads` | UUID v4, partition key |
| `fileName` | S | upload handler | `POST /uploads` | No `/` |
| `size` | N | upload handler | `POST /uploads` | Original size, 1 to 53,687,091,200 |
| `mimeType` | S | upload handler | `POST /uploads` | Default `application/octet-stream` |
| `status` | S | everyone, only via conditional update | every transition | See state machine |
| `createdAt` | S | upload handler | `POST /uploads` | |
| `updatedAt` | S | everyone | every update | |
| `uploadId` | S | upload handler | `POST /uploads` | S3 multipart upload id, removed on `/complete` |
| `partSize` | N | upload handler | `POST /uploads` | 67,108,864 (64 MiB) |
| `partCount` | N | upload handler | `POST /uploads` | `ceil(size / partSize)` |
| `engine` | S | Inspect / Plan | compression start | Absent for `STORED_RAW` |
| `level` | N | Inspect / Plan | compression start | |
| `chunkSize` | N | Plan | compression start | |
| `chunkCount` | N | Plan / Finalize | compression | |
| `compressedSize` | N | Finalize | end of compression | Absent for `STORED_RAW` |
| `manifestKey` | S | Finalize | end of compression | Key `{fileId}/manifest.json` in bucket `compressed` |
| `executionArn` | S | Claim (compression), download handler (restore) | workflow start | Current execution; overwritten per run, used by delete to stop it |
| `restoreExpiresAt` | S | Mark RESTORED | end of restore | Copy valid until then |
| `failureReason` | S | workflow failure handler | on `FAILED` | Short text |

## S3 objects

Written as `bucket / key`. The bucket names are `originals`, `compressed` and `restored`; the key is everything after the bucket.

```
originals   / {fileId}
compressed  / {fileId}/chunks/{index}
compressed  / {fileId}/manifest.json
restored    / {fileId}/{fileName}
```

## State machine

```
UPLOADING -> UPLOADED -> COMPRESSING -> { COMPRESSED | STORED_RAW | FAILED }
COMPRESSED -> RESTORING -> RESTORED -> (expiry) -> COMPRESSED
any state  -> DELETING -> (record removed)
```

Every transition is one DynamoDB `UpdateItem` with a `ConditionExpression` that lists the allowed source states
and sets `updatedAt`. If the condition fails, the caller treats the request as a no-op or a conflict. This is what
deduplicates compression jobs and concurrent restore requests.

| From | To | Triggered by | Owner |
|---|---|---|---|
| (none) | `UPLOADING` | `POST /uploads` | Marcel |
| `UPLOADING` | `UPLOADED` | `POST /uploads/{id}/complete` | Marcel |
| `UPLOADED`, `FAILED` | `COMPRESSING` | Claim step of the compression workflow (`FAILED` allowed for operator re-trigger, UC-08; waits while `UPLOADING`, see D8) | Dorian |
| `COMPRESSING` | `COMPRESSED` | Finalize | Dorian |
| `COMPRESSING` | `STORED_RAW` | Inspect (already compressed or saves < 5 %) | Dorian |
| `COMPRESSING` | `FAILED` | failure handler | Dorian |
| `COMPRESSED` | `RESTORING` | `GET /files/{id}/download` | Marcel |
| `RESTORING` | `RESTORED` | Mark RESTORED | Dorian |
| `RESTORING` | `COMPRESSED` | failed restore (multipart aborted) | Dorian |
| `RESTORED` | `COMPRESSED` | expiry of the restored copy (see decision D1) | Marcel |
| any | `DELETING` | `DELETE /files/{id}` | Marcel |

## Decisions

These points were not covered by the project notes. They are working assumptions, so the team can still object, but
everyone should build against them from now on.

| ID | Decision | Reason |
|---|---|---|
| D1 | **Lazy expiry of restored copies.** `GET /files` and the download handler check `restoreExpiresAt`. If it has passed, the record is moved `RESTORED -> COMPRESSED` with a conditional update and is treated as `COMPRESSED` from then on (a new download starts a new restore). Before returning a URL for a `RESTORED` file, the download handler also does a `HeadObject` on the restored copy, and treats a missing object the same as an expired one. Pre-signed URLs never outlive `restoreExpiresAt`. The S3 lifecycle rule (1 day) only cleans up storage. **Confirmed (Florian).** Do not rely on the rule firing locally: whether LocalStack ever deletes an expired object was not verified, so the lazy check is what actually corrects the status. | S3 lifecycle works in whole days and never updates DynamoDB, so something else must correct the status. Doing it lazily needs no scheduler and no extra component. |
| D2 | **`DELETING` is a real status.** `DELETE` sets it first (allowed from any state), then stops the workflow, aborts open uploads, removes the objects and finally the record. While `DELETING`, downloads return `409` and no new workflow may be claimed (Claim does not list `DELETING` as an allowed source). A retry of a failed delete just continues. | Prevents races between delete and running jobs and makes delete safely repeatable. |
| D3 | **One `executionArn` field**, holding the most recent execution (compression or restore). Delete stops that execution if it is still running. | Only one workflow can run per file at a time because of the conditional updates, so one field is enough. |
| D4 | **`FAILED -> COMPRESSING` is allowed** by the Claim step. The operator re-triggers a failed file by starting the workflow again (UC-08). A file stuck in `UPLOADED` (workflow could not start) is re-triggered the same way. | Gives UC-08 a defined path without a new status. |
| D5 | **A `FAILED` file downloads its original**, because a failed compression always keeps `originals/{fileId}`. | The user never loses access to a file because of an internal failure. |
| D6 | **The server computes the part count** from a fixed 64 MiB part size. The client does not send it. | A client cannot choose an invalid part count, and the part size matches the compression chunk size. |
| D7 | **Stale `UPLOADING` records are ignored for now.** The record stays visible as `UPLOADING` in the list, where the user can delete it. A cleanup job is possible later but not part of the first version. **Amended (Florian):** the abort lifecycle rule on `originals` and `compressed` (7 days) is configured and is correct against real AWS. Whether LocalStack executes it was not verified, and 7 days is longer than any run, so assume abandoned multipart uploads accumulate and are only freed by `make reset`. Relevant to EXP-06, which does ~1000 round trips. | Out of scope for the KPIs and low risk for a single-user system. |
| D8 | **The S3 event arrives before the record is `UPLOADED`.** Assembling the object (`CompleteMultipartUpload`) is what fires the "Object Created" event that starts the compression workflow. Only after that does `/complete` verify the size and set `UPLOADED`. The **Claim step must therefore retry while the status is still `UPLOADING`** (suggestion: every 2 s for up to 60 s) and only fail after that. | Setting `UPLOADED` before assembling would mark files as ready that may fail to assemble. Keeping the order (assemble, verify, then `UPLOADED`) means `UPLOADED` always guarantees a complete, size-checked object. |

### Where the decisions are implemented

- **D1** lazy expiry, **D2** `DELETING`, **D5** download of a `FAILED` file: `backend/internal/filesapi`.
- **D6** part count, **D8** order of assembling and `UPLOADED`: `backend/internal/upload`.
- The state machine itself: `backend/internal/files/status.go` (tests compare it with the table above).

### Who needs to confirm what

- **Dorian:** D2 (Claim must not accept `DELETING`), D3, D4, and **D8** (Claim retries while the status is `UPLOADING`).
- **Florian:** D1 and D7 are confirmed, see the notes in the table. The lifecycle rules are implemented in `infra/storage.tf`; the compression trigger is in `infra/events.tf`.
- **Robert:** nothing blocking. Status names and fields are fixed, so he can read them for KPIs.
