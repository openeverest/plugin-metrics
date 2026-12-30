IMG ?= ghcr.io/openeverest/plugin-metrics:dev
CHART_DIR ?= charts/plugin-metrics

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

##@ Build

.PHONY: build-frontend
build-frontend: ## Build the frontend bundle into dist/main.js.
	npm run build

.PHONY: docker-build
docker-build: build-frontend ## Build the plugin image (IMG) for linux/amd64.
	docker buildx build --platform linux/amd64 -t $(IMG) .

.PHONY: test
test: ## Run backend and frontend tests.
	cd backend && go test ./...
	npm test

##@ OpenEverest contract

# classgen writes the stamp of the core version in tools/go.mod. It has its own
# module because core needs newer Go and Kubernetes modules than the backend.
CLASSGEN = cd tools && go tool classgen
GENERATED_FILES = $(CHART_DIR)/Chart.yaml $(CHART_DIR)/templates/_openeverest_contract.tpl

.PHONY: generate
generate: ## Stamp the chart with the OpenEverest contract version of the core in tools/go.mod.
	$(CLASSGEN) stamp --chart-dir ../$(CHART_DIR)

.PHONY: verify
verify: generate ## Fail when the stamp is stale or missing from the chart's Plugin.
	@if [ -n "$$(git status --porcelain -- $(GENERATED_FILES))" ]; then \
		echo "The stamp is out of date: run 'make generate' and commit the result."; \
		git --no-pager diff -- $(GENERATED_FILES); \
		exit 1; \
	fi
	$(CLASSGEN) verify --chart-dir ../$(CHART_DIR)

.PHONY: verify-release
verify-release: ## Fail unless the chart is stamped with a released OpenEverest version.
	$(CLASSGEN) verify --chart-dir ../$(CHART_DIR) --release

##@ Cluster

.PHONY: k3d-cluster-up
k3d-cluster-up: ## Create a local k3d cluster for development.
	$(info Creating k3d cluster for testing)
	k3d cluster create --config ./dev/k3d_config.yaml

.PHONY: k3d-cluster-down
k3d-cluster-down: ## Delete the local k3d cluster.
	$(info Destroying k3d test cluster)
	k3d cluster delete --config ./dev/k3d_config.yaml

.PHONY: k3d-cluster-reset
k3d-cluster-reset: k3d-cluster-down k3d-cluster-up ## Reset the local k3d cluster.

##@ Tilt Development

.PHONY: dev-up
dev-up: k3d-cluster-up ## Create the k3d cluster and start the Tilt dev environment.
	tilt up -f dev/Tiltfile

.PHONY: dev-down
dev-down: ## Stop the Tilt dev environment (keeps the cluster).
	tilt down -f dev/Tiltfile

.PHONY: dev-destroy
dev-destroy: k3d-cluster-down ## Stop Tilt and delete the k3d cluster.
