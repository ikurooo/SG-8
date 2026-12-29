# Serverless File Compression Platform

A single-user, Dropbox-like file store that compresses files in the background after upload.
Everything runs locally on [LocalStack](https://www.localstack.cloud/), so AWS spend is €0.

## Prerequisites (macOS)

```bash
brew install --cask docker                  # then start Docker Desktop
brew install awscli
brew tap hashicorp/tap && brew install hashicorp/tap/terraform
```

You also need `make` (included with the Xcode command line tools: `xcode-select --install`).

## Quick start

```bash
git clone <repo-url> && cd <repo>
cp .env.example .env     # add your own LOCALSTACK_AUTH_TOKEN if the image asks for one
source env.sh            # required in every new terminal
make up                  # starts LocalStack and waits until it is healthy
make deploy              # creates buckets, table, ... with Terraform
aws s3 ls                # should list: originals, compressed, restored
```

## Commands

| Command | What it does |
|---|---|
| `make up` | Start LocalStack and wait until healthy |
| `make down` | Stop LocalStack |
| `make deploy` | Build, then `terraform init` + `apply` against LocalStack |
| `make destroy` | Remove everything Terraform created |
| `make reset` | Wipe LocalStack and Terraform state, then start fresh |
| `make health` | Show the status of the emulated services |
| `make build` | Build the Lambda binaries into `backend/build/` (also run by `make deploy`) |
| `make test` | Unit tests, no LocalStack needed |
| `make test-integration` | Go code against the real DynamoDB table (needs `make up && make deploy`) |
| `make test-e2e` | The deployed system through the API: API Gateway, Lambda, S3, DynamoDB |
| `make test-all` | All three, in this order |
| `make cli` | Build the command line client `bin/fcli` |
| `make roundtrip` | Repeated upload, download and SHA-256 comparison against the deployed API |

## Repository layout

```
docker-compose.yml   LocalStack (pinned version)
env.sh               dummy AWS credentials + endpoint (source it)
.env.example         template for your local, uncommitted .env
Makefile             shortcuts for the commands above
infra/               Terraform: buckets, DynamoDB table, API Gateway, Lambdas
infra/events.tf      the trigger: S3 event -> EventBridge -> compression workflow, plus its DLQ
backend/cmd/         one folder per Lambda: upload, files, download, inspect, compress, decompress
backend/internal/    shared code: files (state machine, store), upload, filesapi, httpx, apierr
backend/e2e/         end-to-end tests against the deployed system
backend/cmd/cli/     command line client (upload, download, list, delete, roundtrip)
backend/internal/client/   the client library behind it
backend/internal/fakeapi/  in-memory fake of the API, used to test the client
openapi.yaml         REST API contract
docs/files-record.md DynamoDB `files` record and status transitions
```

## The compression trigger

An upload finishing in `originals` puts an `Object Created` event on the EventBridge
default bus, and a rule starts the compression workflow with
`{fileId, bucket, key, size}`.

The rule is **off until the workflow exists**. Until someone passes a real ARN, an
upload simply stays `UPLOADED` and an operator re-triggers it (UC-08):

```bash
terraform -chdir=infra apply -var compression_state_machine_arn=arn:aws:states:...
```

Events that cannot start the workflow go to the `compression-trigger-dlq` queue, with
the reason in the message attributes:

```bash
aws --endpoint-url http://localhost:4566 sqs receive-message \
  --queue-url $(terraform -chdir=infra output -raw trigger_dlq_url) \
  --message-attribute-names All
```

Lifecycle rules (`restored` expires after 1 day, stale multipart uploads are aborted
after 7) are configured but it was never checked whether LocalStack enforces them, so
do not rely on them locally. See D1 and D7 in `docs/files-record.md`.

## Rules of the road

- **If it isn't in Terraform, it doesn't exist.** Don't create resources by hand with `aws ... create-*` or `mb`.
  If you did, run `make reset` before `make deploy`, otherwise you get `BucketAlreadyOwnedByYou`.
- **Never commit `.env`** or any auth token.
- **Run `source env.sh` in every new terminal**, otherwise `aws` talks to real AWS.

## Troubleshooting

- `InvalidAccessKeyId` → `env.sh` was not sourced in this terminal. Check `echo $AWS_ENDPOINT_URL`.
- `BucketAlreadyOwnedByYou` or similar "already exists" errors → `make reset`, then `make deploy`.
- `dial tcp: lookup localhost ... no such host` during `make deploy` -> your `/etc/hosts` has no
  `127.0.0.1 localhost` line. Terraform reads that file directly and does not fall back to systemd-resolved.
- `InvalidClientTokenId` from `aws sqs ...` -> aws-cli v1 ignores `AWS_ENDPOINT_URL` for SQS.
  Pass `--endpoint-url http://localhost:4566` explicitly.
- `make up` times out → run `docker compose logs localstack`. Is Docker running? Does the image ask for an auth token?

## Further reading

- API contract: [`openapi.yaml`](openapi.yaml)
- Data model and state machine: [`docs/files-record.md`](docs/files-record.md)

## Command line client

`make cli` builds `bin/fcli`. It needs the API address:

```bash
export API_URL=$(terraform -chdir=infra output -raw api_url)

bin/fcli upload  big.zip                 # parallel parts; on failure it prints how to resume
bin/fcli upload  -resume FILE_ID big.zip # continue where it stopped
bin/fcli list
bin/fcli download -o copy.zip FILE_ID    # compressed files are restored first, it waits
bin/fcli delete  FILE_ID
```

Put flags before arguments. `-v` logs every step, `-parallel N` sets how many parts are
uploaded at once. `bin/fcli help` shows everything.

### Measuring the end-to-end success rate (KPI-06 / EXP-06)

`roundtrip` uploads generated data, waits until it is compressed, downloads it, compares
the SHA-256 with the original, and deletes it again. Failures never stop the run.

```bash
bin/fcli roundtrip -n 1000 -size 100MB -kind text   -out text.jsonl     # compressible data
bin/fcli roundtrip -n 200  -size 100MB -kind random -out random.jsonl   # incompressible data
bin/fcli roundtrip -n 5    -size 10GB  -kind text   -out large.jsonl
```

- Exit code `0` means every round trip was byte-identical, `1` means at least one failed.
- `-out` appends one JSON line per round (sizes, timings, status, SHA-256, the stage that
  failed). That file is the raw data for the evaluation.
- The end shows success rate and median/p95 timings. Sizes: `MB` = 10^6 bytes, `MiB` = 2^20.
- Until the trigger and the compression workflow exist, add `-wait-compress=false`: the
  original is downloaded instead (this is what `make roundtrip` does by default).
- `compressWaitSec` includes the event delay and the 2 s polling, so use it as an
  upper bound. Measure compression time itself (KPI-03) from the Step Functions history.
- 99.9 % needs at least 1000 rounds to say anything: one failure in 100 rounds is already 99 %.
