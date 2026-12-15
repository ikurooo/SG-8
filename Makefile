.PHONY: up down reset health deploy destroy test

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
	rm -rf .localstack infra/terraform.tfstate*
	$(MAKE) up

health:
	curl -s localhost:4566/_localstack/health

deploy:
	terraform -chdir=infra init -input=false
	terraform -chdir=infra apply -auto-approve

destroy:
	terraform -chdir=infra destroy -auto-approve

test:
	cd backend && go test -v ./...

test-int:
	cd backend && go test -tags integration ./internal/files -v
