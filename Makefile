# ─── Image & deploy variables ─────────────────────────────────────────────────
NAME         ?= vtafarm-api
REGISTRY     ?= ghcr.io/ic3software
IMAGE        ?= $(REGISTRY)/$(NAME)
CHART_REGISTRY ?= oci://$(REGISTRY)/charts
CHART_DIR    ?= .charts
VERSION      ?= $(shell awk '/^version:/{print $$2; exit}' helm/$(NAME)/Chart.yaml)
TAG          ?= $(shell git rev-parse --short HEAD)
# The cluster nodes are x86, this laptop is not.
PLATFORM     ?= linux/amd64
NAMESPACE    ?= default
DEPLOY_ENV   ?= production
INGRESS_HOST ?=
FRONTEND_HOST ?=
CLUSTER_DOMAIN ?=

# ─── Dev cluster ──────────────────────────────────────────────────────────────
# The database is shared and lives here — see docs/shared-dev-database.md.
DEV_CONTEXT  ?= rke2-vtafarm-dev
DEV_DB       ?= vtafarm-dev-postgres
DB_PORT      ?= 5432
VAULT_PORT   ?= 8200
METRICS_PORT ?= 9091
METRICS_NAMESPACE ?= monitoring
METRICS_SERVICE ?= thanos-query
LOGGING_PORT ?= 3100
LOGGING_NAMESPACE ?= logging
LOGGING_SERVICE ?= loki-gateway
DEV_API_BASE ?= http://localhost:8080
DEV_WALLET_SEED_FILE ?= .dev/keyring-wallet.seed

.PHONY: build test check-pg-image gen-keypair gen-farm-key dev-claim dev-keyring-sign-in tidy dev dev-placement dev-backup-cleanup \
        migrate migrate-down migrate-new enroll enroll-prod \
        deploy-db forward-db forward-vault forward-metrics forward-logging \
        image-build image-push \
        release release-check release-image release-chart release-github \
        deploy

# ─── Local ────────────────────────────────────────────────────────────────────
build:
	go build -o bin/api ./main.go

# Same checks CI runs (.github/workflows)
test: check-pg-image
	go vet ./...
	go test ./...

# Dev and production must run the identical PostgreSQL image — a version that
# only differs locally turns "works on dev" into a guess. Enforced here rather
# than by convention, because the two files are edited months apart.
check-pg-image:
	@dev=$$(grep -o 'postgres:[0-9a-z.-]*' k8s/dev-postgres/deployment.yaml); \
	prod=$$(grep -o 'postgres:[0-9a-z.-]*' helm/vtafarm-api/values.yaml); \
	if [ "$$dev" != "$$prod" ]; then \
	  echo "PostgreSQL image mismatch:"; \
	  echo "  k8s/dev-postgres/deployment.yaml : $$dev"; \
	  echo "  helm/vtafarm-api/values.yaml     : $$prod"; \
	  exit 1; \
	fi; \
	echo "PostgreSQL image matches in dev and production: $$dev"

gen-keypair:
	go run ./cmd/gen-keypair

gen-farm-key:
	@test -n "$(FARM_DID)" || (echo "usage: make gen-farm-key FARM_DID=did:webvh:... TRUST_TASK_BASE=https://api.example.com/trust-task SIGN_IN_PORTAL_URL=https://farm.example.com/login"; exit 1)
	@test -n "$(TRUST_TASK_BASE)" || (echo "usage: make gen-farm-key FARM_DID=did:webvh:... TRUST_TASK_BASE=https://api.example.com/trust-task SIGN_IN_PORTAL_URL=https://farm.example.com/login"; exit 1)
	@test -n "$(SIGN_IN_PORTAL_URL)" || (echo "usage: make gen-farm-key FARM_DID=did:webvh:... TRUST_TASK_BASE=https://api.example.com/trust-task SIGN_IN_PORTAL_URL=https://farm.example.com/login"; exit 1)
	go run ./cmd/gen-farm-key "$(FARM_DID)" "$(TRUST_TASK_BASE)" "$(SIGN_IN_PORTAL_URL)"

dev-claim:
	@test -n "$(HANDLE)" || (echo "usage: make dev-claim HANDLE=<QR claim ID> FARM_DID=<Farm DID>"; exit 1)
	@test -n "$(FARM_DID)" || (echo "usage: make dev-claim HANDLE=<QR claim ID> FARM_DID=<Farm DID>"; exit 1)
	go run ./cmd/dev-vta-claim -api-base "$(DEV_API_BASE)" -handle "$(HANDLE)" -farm-did "$(FARM_DID)" -wallet-seed-file "$(DEV_WALLET_SEED_FILE)"

dev-keyring-sign-in:
	@test -n "$(REQUEST_ID)" || (echo "usage: make dev-keyring-sign-in REQUEST_ID=<QR request ID> FARM_DID=<Farm DID>"; exit 1)
	@test -n "$(FARM_DID)" || (echo "usage: make dev-keyring-sign-in REQUEST_ID=<QR request ID> FARM_DID=<Farm DID>"; exit 1)
	go run ./cmd/dev-keyring-sign-in -api-base "$(DEV_API_BASE)" -request-id "$(REQUEST_ID)" -farm-did "$(FARM_DID)" -wallet-seed-file "$(DEV_WALLET_SEED_FILE)"

tidy:
	go mod tidy

# Start the API with Air hot-reload. The database is the shared one in the dev
# cluster, so `make forward-db` must already be running in another terminal —
# checked here because otherwise the failure is a bare "connection refused".
# The probe is bash's /dev/tcp rather than nc: netcat is not installed by
# default on every distro, and a missing nc made this check report the tunnel
# as down when it was up.
dev:
	@bash -c 'exec 3<>/dev/tcp/localhost/$(DB_PORT)' 2>/dev/null || { \
	  echo "Nothing listening on localhost:$(DB_PORT)."; \
	  echo "Start the tunnel to the shared dev database first, in another terminal:"; \
	  echo ""; \
	  echo "    make forward-db"; \
	  echo ""; \
	  exit 1; \
	}
	air

# Run the placement controller beside the local API. It reads the same .env,
# shared database tunnel, and kubeconfig as the API. Keep PLACEMENT_MODE disabled
# unless the team has agreed on the canary sessions being exercised.
dev-placement:
	@bash -c 'exec 3<>/dev/tcp/localhost/$(DB_PORT)' 2>/dev/null || { \
	  echo "Nothing listening on localhost:$(DB_PORT)."; \
	  echo "Start the tunnel first: make forward-db"; \
	  exit 1; \
	}
	@current_context=$$(kubectl config current-context 2>/dev/null); \
	if [[ "$$current_context" != "$(DEV_CONTEXT)" ]]; then \
	  echo "Placement worker refused to start: current context is '$$current_context'."; \
	  echo "Expected the shared development cluster: $(DEV_CONTEXT)"; \
	  exit 1; \
	fi
	go run ./cmd/placement-worker

dev-backup-cleanup:
	go run ./cmd/backup-cleanup -dev

# ─── Migrations (run locally against DB_HOST=localhost) ───────────────────────
# Usage: make migrate-new NAME=create_users
migrate-new:
	@test -n "$(NAME)" || (echo "Usage: make migrate-new NAME=<name>"; exit 1)
	@n=$$(ls migrations/*.up.sql 2>/dev/null | wc -l | tr -d ' '); \
	seq=$$(printf "%06d" $$((n + 1))); \
	touch migrations/$${seq}_$(NAME).up.sql migrations/$${seq}_$(NAME).down.sql; \
	echo "Created migrations/$${seq}_$(NAME).{up,down}.sql"

migrate:
	go run ./cmd/migrate up

migrate-down:
	go run ./cmd/migrate down

enroll:
	go run ./cmd/enroll

enroll-prod:
	kubectl exec -n $(NAMESPACE) deploy/$(NAME) -- ./enroll

# ─── Dev cluster ──────────────────────────────────────────────────────────────
# Deploy / update the shared database. Applies only — the PVC is never deleted
# here, so team data survives every redeploy. The context is explicit so this
# can't land in docker-desktop by accident.
deploy-db:
	kubectl --context $(DEV_CONTEXT) apply -f k8s/dev-postgres/

# Tunnels. Keep each running in its own terminal while developing. The loops are
# not cosmetic: kubectl port-forward dies on a dropped connection or a pod
# restart and never comes back on its own.
forward-db:
	@echo "Forwarding $(DEV_CONTEXT) svc/$(DEV_DB) → localhost:$(DB_PORT)  (Ctrl-C to stop)"
	@trap 'exit 0' INT; while true; do \
	  kubectl --context $(DEV_CONTEXT) port-forward svc/$(DEV_DB) $(DB_PORT):5432 || true; \
	  echo "port-forward dropped — reconnecting in 2s"; \
	  sleep 2; \
	done

forward-vault:
	@echo "Forwarding $(DEV_CONTEXT) vault/svc/vault → localhost:$(VAULT_PORT)  (Ctrl-C to stop)"
	@trap 'exit 0' INT; while true; do \
	  kubectl --context $(DEV_CONTEXT) port-forward -n vault svc/vault $(VAULT_PORT):8200 || true; \
	  echo "port-forward dropped — reconnecting in 2s"; \
	  sleep 2; \
	done

forward-metrics:
	@echo "Forwarding $(DEV_CONTEXT) $(METRICS_NAMESPACE)/svc/$(METRICS_SERVICE) → localhost:$(METRICS_PORT)  (Ctrl-C to stop)"
	@trap 'exit 0' INT; while true; do \
	  kubectl --context $(DEV_CONTEXT) port-forward -n $(METRICS_NAMESPACE) svc/$(METRICS_SERVICE) $(METRICS_PORT):9090 || true; \
	  echo "port-forward dropped — reconnecting in 2s"; \
	  sleep 2; \
	done

forward-logging:
	@echo "Forwarding $(DEV_CONTEXT) $(LOGGING_NAMESPACE)/svc/$(LOGGING_SERVICE) → localhost:$(LOGGING_PORT)  (Ctrl-C to stop)"
	@trap 'exit 0' INT; while true; do \
	  kubectl --context $(DEV_CONTEXT) port-forward -n $(LOGGING_NAMESPACE) svc/$(LOGGING_SERVICE) $(LOGGING_PORT):80 || true; \
	  echo "port-forward dropped — reconnecting in 2s"; \
	  sleep 2; \
	done

# ─── GHCR ─────────────────────────────────────────────────────────────────────
image-build:
	docker build --platform $(PLATFORM) -t $(IMAGE):$(TAG) .

image-push: image-build
	docker push $(IMAGE):$(TAG)

release:
	@$(MAKE) release-check
	@$(MAKE) release-image
	@$(MAKE) release-chart
	@$(MAKE) release-github

release-check:
	@tag="v$(VERSION)"; \
	if ! git diff --quiet || ! git diff --cached --quiet; then \
	  echo "release requires a clean working tree"; \
	  exit 1; \
	fi; \
	if ! git tag -v "$$tag" >/dev/null 2>&1; then \
	  echo "missing or invalid signed tag: $$tag"; \
	  exit 1; \
	fi; \
	tagged_commit=$$(git rev-list -n 1 "$$tag"); \
	head_commit=$$(git rev-parse HEAD); \
	if [ "$$tagged_commit" != "$$head_commit" ]; then \
	  echo "$$tag points to $$tagged_commit, not HEAD $$head_commit"; \
	  exit 1; \
	fi

release-image:
	docker buildx build --platform $(PLATFORM) -t $(IMAGE):$(VERSION) --push .

release-chart:
	@mkdir -p $(CHART_DIR)
	helm package helm/$(NAME) -d $(CHART_DIR)
	helm push $(CHART_DIR)/$(NAME)-$(VERSION).tgz $(CHART_REGISTRY)

release-github: release-check
	@tag="v$(VERSION)"; \
	notes=$$(mktemp); \
	trap 'rm -f "$$notes"' EXIT; \
	awk -v tag="$$tag" 'index($$0, "## [" tag "]") == 1 { found=1; f=1; next } f && /^## \[/ { exit } f; END { if (!found) exit 1 }' CHANGELOG.md > "$$notes" || { \
	  echo "missing changelog section for $$tag"; \
	  exit 1; \
	}; \
	git push origin "$$tag" || exit 1; \
	if gh release view "$$tag" >/dev/null 2>&1; then \
	  echo "GitHub release $$tag already exists"; \
	  exit 0; \
	fi; \
	gh release create "$$tag" --notes-file "$$notes"

# ─── Kubernetes (Helm) ────────────────────────────────────────────────────────
# Deploys both API and PostgreSQL as one release.
# helm uninstall vtafarm-api → removes everything.
# Pre-requisite: kubectl apply -f k8s/postgresql-secret.yaml (one-time, before first deploy)
# Usage: make deploy [DOCKER_USERNAME=xxx] [TAG=abc1234]
deploy:
	helm upgrade $(NAME) ./helm/vtafarm-api \
	  --set image.repository=$(IMAGE) \
	  --set image.tag=$(TAG) \
	  --set app.env=$(DEPLOY_ENV) \
	  --set ingress.host=$(INGRESS_HOST) \
	  --set frontendHost=$(FRONTEND_HOST) \
	  --set cluster.domain=$(CLUSTER_DOMAIN) \
	  --install --atomic --timeout=10m \
	  --namespace=$(NAMESPACE)
