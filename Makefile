# drydock: one command to a sandboxed-agent stack on kind.
# Compatible with GNU Make 3.81 (the macOS default).
include install/versions.env

SHELL := bash
.DEFAULT_GOAL := help

# Pinned tools in .bin and the repo-local kubeconfig win over anything on the host.
export PATH := $(CURDIR)/.bin:$(PATH)
export KUBECONFIG := $(CURDIR)/.kube/config

INFERENCE_PROFILE ?= mock

TF_DIR := terraform/kind
TF_VARS := -var node_image=$(KIND_NODE_IMAGE) -var kubeconfig_path=$(CURDIR)/.kube/config
MOCK_IMAGE := drydock/mock-llm
SHELL_DIRS := hack profiles images

.PHONY: help tools cluster install gateway build image image-load subscription-image profile security agent up down task ui \
	lint lint-prereqs test drift e2e

help: ## List the available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' Makefile

tools: ## Download and sha256-verify the pinned tools into .bin
	hack/tools.sh

cluster: ## Create the kind cluster with Terraform (kubeconfig in .kube/config)
	mkdir -p .kube
	terraform -chdir=$(TF_DIR) init -input=false -lockfile=readonly
	terraform -chdir=$(TF_DIR) apply -input=false -auto-approve $(TF_VARS)

install: ## Install kagent and Substrate with the pinned CLI
	hack/install-kagent.sh

gateway: ## Install the Gateway API CRDs and agentgateway
	hack/install-gateway.sh

build: ## Build all packages and cross-compile the mock for linux/amd64 and linux/arm64
	go build ./...
	GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/mock-llm
	GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/mock-llm

image: ## Build the mock LLM image for amd64 and arm64; tag the Docker server's arch as :dev
	docker build --platform linux/amd64 -t $(MOCK_IMAGE):dev-amd64 .
	docker build --platform linux/arm64 -t $(MOCK_IMAGE):dev-arm64 .
	arch=$$(docker version --format '{{.Server.Arch}}') && \
	case "$$arch" in aarch64) arch=arm64 ;; x86_64) arch=amd64 ;; esac && \
	docker tag $(MOCK_IMAGE):dev-$$arch $(MOCK_IMAGE):dev

image-load: image ## Load the mock image into the kind cluster
	kind load docker-image $(MOCK_IMAGE):dev --name drydock

subscription-image: ## Opt-in Claude subscription mode: build the wrapper image, publish it to a local registry, apply its Harness
	hack/subscription-image.sh

profile: ## Apply the inference profile (INFERENCE_PROFILE=mock|anthropic, default mock)
	hack/profile.sh $(INFERENCE_PROFILE)

security: ## Apply the controller-auth manifests: orchestrator ServiceAccount and Role, NetworkPolicies
	hack/security.sh

agent: ## Create the model configs and the sample agent
	kubectl apply --server-side -f agents/models -f agents/sample
	kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m

up: ## Create the whole stack: tools, cluster, kagent, gateway, image, profile, security, agent
	$(MAKE) tools
	$(MAKE) cluster
	$(MAKE) install
	$(MAKE) gateway
	$(MAKE) image-load
	$(MAKE) profile
	$(MAKE) security
	$(MAKE) agent

down: ## Destroy the kind cluster and the local subscription-image registry
	terraform -chdir=$(TF_DIR) init -input=false -lockfile=readonly
	terraform -chdir=$(TF_DIR) destroy -input=false -auto-approve $(TF_VARS)
	-docker rm -f drydock-registry >/dev/null 2>&1

task: ## Send a task to the sample agent: make task TASK="..."
	@test -n "$$TASK" || { echo 'usage: make task TASK="what to do"' >&2; exit 2; }
	hack/task.sh "$$TASK"

ui: ## Unavailable while controller authentication is on (see docs/m1.md)
	@echo 'make ui is unavailable: the controller now requires a bearer token and the stock UI cannot send one.' >&2
	@echo 'The M2 `drydock ui` will open the UI with an injected token. See docs/m1.md, "Security fix".' >&2
	@exit 1

lint-prereqs:
	@for t in golangci-lint:'brew install golangci-lint (or https://golangci-lint.run/welcome/install/)' \
		shellcheck:'brew install shellcheck (or apt-get install shellcheck)' \
		tflint:'brew install tflint (or https://github.com/terraform-linters/tflint)' \
		terraform:'brew install hashicorp/tap/terraform (or https://developer.hashicorp.com/terraform/install)' \
		gitleaks:'run make tools'; do \
		command -v "$${t%%:*}" >/dev/null 2>&1 || { echo "missing tool: $${t%%:*}; install: $${t#*:}" >&2; exit 1; }; \
	done

lint: lint-prereqs ## Run every static check, including the secrets scan
	hack/check-versions.sh
	go mod tidy -diff
	golangci-lint run
	shellcheck $$(find $(SHELL_DIRS) -name '*.sh' | sort)
	go tool shfmt -d -i 2 -ci $(SHELL_DIRS)
	go tool actionlint
	terraform fmt -check -recursive terraform
	terraform -chdir=$(TF_DIR) init -input=false -backend=false -lockfile=readonly
	terraform -chdir=$(TF_DIR) validate
	tflint --config="$(CURDIR)/.tflint.hcl" --chdir=$(TF_DIR)
	go tool kubeconform -strict -ignore-missing-schemas -kubernetes-version 1.37.0 -summary profiles agents install/security test/e2e/testdata
	gitleaks dir --config .gitleaks.toml --redact --no-banner .
	@if git rev-parse --verify --quiet HEAD >/dev/null 2>&1; then \
		echo "gitleaks git: scanning commit history"; \
		gitleaks git --config .gitleaks.toml --redact --verbose --no-banner .; \
	else \
		echo "gitleaks git: no commits yet, skipping history scan"; \
	fi

test: ## Run unit tests with the race detector; fail under 85.0% total coverage
	go test -race -coverprofile=coverage.out ./...
	@total=$$(go tool cover -func=coverage.out | awk '/^total:/ {gsub("%", "", $$3); print $$3}'); \
	echo "total coverage: $$total%"; \
	awk -v t="$$total" 'BEGIN {exit !(t + 0 >= 85.0)}' || { echo "coverage $$total% is below 85.0%" >&2; exit 1; }

drift: ## Fail if the kagent install plan differs from install/kagent-export or an image base is stale
	hack/drift.sh
	hack/check-images.sh

e2e: ## Run the end-to-end tests against the running cluster
	go test -tags e2e -count=1 -timeout 25m -v ./test/e2e/...
