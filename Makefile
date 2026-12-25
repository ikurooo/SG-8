.PHONY: up down reset health build deploy destroy test test-integration test-e2e test-all require-localstack cli roundtrip

# Pick the Lambda architecture that matches this machine's Docker.
UNAME_M := $(shell uname -m)
ifeq ($(UNAME_M),x86_64)
  GOARCH := amd64
  TFARCH := x86_64
else
  GOARCH := arm64
  TFARCH := arm64
endif

up:
	docker compose up -d
	@echo "Waiting for LocalStack..."
	@for i in $$(seq 1 60); do \
		curl -sf localhost:4566/_localstack/health >/dev/null && echo "LocalStack ready" && exit 0; \
		sleep 1; \
	done; \
	echo "LocalStack did not become healthy in 60s, check: docker compose logs localstack"; exit 1

down:
	docker compose down

reset:
	docker compose down -v
	rm -rf volume .localstack infra/terraform.tfstate*
	$(MAKE) up

health:
	curl -s localhost:4566/_localstack/health

build:
	mkdir -p backend/build
	@for fn in upload files download inspect compress decompress; do \
		echo "building $$fn"; \
		mkdir -p backend/build/$$fn; \
		(cd backend && GOOS=linux GOARCH=$(GOARCH) CGO_ENABLED=0 go build -tags lambda.norpc -o build/$$fn/bootstrap ./cmd/$$fn) || exit 1; \
		(cd backend/build/$$fn && rm -f ../$$fn.zip && zip -q -X ../$$fn.zip bootstrap) || exit 1; \
	done

deploy: build
	terraform -chdir=infra init -input=false
	terraform -chdir=infra apply -auto-approve -var lambda_architecture=$(TFARCH)

destroy:
	terraform -chdir=infra destroy -auto-approve -var lambda_architecture=$(TFARCH)

# ---- Tests ----------------------------------------------------------------
# test              unit tests, no LocalStack needed
# test-integration  Go code against the real DynamoDB table (needs: make up && make deploy)
# test-e2e          the deployed system through the API (needs: make up && make deploy)
# test-all          all three, in this order

require-localstack:
	@curl -sf localhost:4566/_localstack/health >/dev/null || { echo "LocalStack is not running. Run: make up && make deploy"; exit 1; }

test:
	cd backend && go test ./...

test-integration: require-localstack
	cd backend && go test -tags integration -count=1 ./...

test-e2e: require-localstack
	@API_URL=$$(terraform -chdir=infra output -raw api_url 2>/dev/null) || { echo "No deployment found. Run: make deploy"; exit 1; }; \
	cd backend && API_URL=$$API_URL go test -tags e2e -count=1 -v ./e2e/...

test-all: test test-integration test-e2e

# ---- Command line client ---------------------------------------------------
# make cli         build bin/fcli for this machine
# make roundtrip   repeated upload -> download -> compare against the deployed API
#                  override the options:  make roundtrip ROUNDTRIP_ARGS="-n 20 -size 1GiB"

cli:
	cd backend && go build -o ../bin/fcli ./cmd/cli

ROUNDTRIP_ARGS ?= -n 3 -size 50MB -wait-compress=false

roundtrip: cli require-localstack
	@API_URL=$$(terraform -chdir=infra output -raw api_url 2>/dev/null) || { echo "No deployment found. Run: make deploy"; exit 1; }; \
	echo "API: $$API_URL"; \
	API_URL=$$API_URL ./bin/fcli roundtrip $(ROUNDTRIP_ARGS)
