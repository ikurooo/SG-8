# SG-8

## Prerequisites (macOS)

```bash
brew install awscli
brew tap hashicorp/tap && brew install hashicorp/tap/terraform
```

You also need `make` (included with the Xcode command line tools: `xcode-select --install`).

## Quick start

```bash
cp .env.example .env
source env.sh
make up
make deploy
```

## Commands

| Command | What it does |
|---|---|
| `make up` | Start LocalStack and wait until healthy |
| `make down` | Stop LocalStack |
| `make deploy` | `terraform init` + `apply` against LocalStack |
| `make destroy` | Remove everything Terraform created |
| `make reset` | Wipe LocalStack and Terraform state, then start fresh |
| `make health` | Show the status of the emulated services |

## Repository layout

```
docker-compose.yml   LocalStack (pinned version)
env.sh               dummy AWS credentials + endpoint (source it)
.env.example         template for your local, uncommitted .env
Makefile             shortcuts for the commands above
infra/               Terraform: buckets, DynamoDB table, API, Lambdas
openapi.yaml         REST API contract
docs/files-record.md DynamoDB `files` record and status transitions
```

## Further reading

- API contract: [`openapi.yaml`](openapi.yaml)
- Data model and state machine: [`docs/files-record.md`](docs/files-record.md)
