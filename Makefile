.PHONY: ui dev build check check-stages test test-web vet pentest e2e-web image-scan clean

WEB_DIR := web
E2E_DIR := e2e
DIST_SRC := $(WEB_DIR)/dist
DIST_DST := internal/webui/dist

ui:
	cd $(WEB_DIR) && npm ci --no-audit --no-fund
	cd $(WEB_DIR) && npm run build
	find $(DIST_DST) -mindepth 1 ! -name .keep -delete
	cp -R $(DIST_SRC)/. $(DIST_DST)/

dev: ui
	go run ./cmd/ByteBucket

build: ui
	CGO_ENABLED=0 go build -o ./build/ByteBucket ./cmd/ByteBucket

check:
	+@scripts/check

check-stages:
	scripts/test-check
	$(MAKE) vet
	$(MAKE) test
	$(MAKE) test-web
	$(MAKE) e2e-web
	$(MAKE) image-scan

test-web:
	cd $(WEB_DIR) && npm ci --no-audit --no-fund && npm test

vet:
	go vet ./...

# CGO_ENABLED=0 matches the shipped binary (see build target + Dockerfile) and
# sidesteps a cgo init crash in go-m1cpu — a transitive testcontainers dep we
# never call — under Go 1.26+ on darwin/arm64. Its non-cgo stub is selected
# instead, so the E2E suite tests the exact build mode we deploy.
test:
	bash -o pipefail -c 'CGO_ENABLED=0 go test -count=1 -json ./... | go run ./scripts/testgate'

# pentest brings up bytebucket + an isolated attacker container, runs the
# probe suite over the docker network, propagates the attacker's exit code,
# and tears everything down regardless of outcome.
pentest:
	@trap 'docker compose -f scripts/pentest/docker-compose.yml down -v --remove-orphans >/dev/null 2>&1' EXIT; \
	docker compose -f scripts/pentest/docker-compose.yml up --build --abort-on-container-exit --exit-code-from pentest

# e2e-web drives the admin UI in a real browser (Playwright/Chromium) against a
# freshly-built container. The browser toolchain lives in e2e/ — isolated from
# the web build so the production image never pulls Playwright or its browsers.
# The container is always torn down with its volume, so every run starts from a
# clean store (the fsync/retention specs depend on the default startup state).
BROWSER_COMPOSE := docker compose -f docker/compose.yml -f scripts/browser.compose.yml
e2e-web: export PLAYWRIGHT_BROWSERS_PATH := 0
e2e-web:
	cd $(E2E_DIR) && npm ci --no-audit --no-fund && npm run install-browser
	@set -eu; export COMPOSE_PROJECT_NAME=bytebucket-e2e-$$$$; \
	trap '$(BROWSER_COMPOSE) down -v --remove-orphans --rmi local || exit 1' EXIT; \
	$(BROWSER_COMPOSE) up --build -d; \
	address=$$($(BROWSER_COMPOSE) port bytebucket 9001); \
	case "$$address" in 127.0.0.1:*) ;; *) exit 1 ;; esac; \
	export BB_ADMIN_URL=http://$$address; \
	curl -fsS --retry 60 --retry-delay 1 --retry-connrefused --max-time 3 "$$BB_ADMIN_URL/health" >/dev/null; \
	( cd $(E2E_DIR) && npm test )

# image-scan builds the production image, then runs trivy against it inside
# a throwaway container so no local trivy install is required. We gate on
# HIGH and CRITICAL findings only — Go std lib advisories often land as
# MEDIUM and would force a release-block on every weekly DB refresh.
#
# The trivy image is pinned rather than :latest so the gate is reproducible:
# a floating tag silently keeps whatever version the host already cached.
#
# Two different flags cover two different things, and conflating them is how
# the Dockerfile checks went unrun. --scanners misconfig reads IaC files in
# the image filesystem; --image-config-scanners misconfig reads the image
# config (the Dockerfile). Only the latter catches DS-0002, "image user
# should not be root" (HIGH) — that is the regression this target exists to
# block. The remaining image-config rules, DS-0026 (no HEALTHCHECK) among
# them, are below HIGH and so stay informational.
IMAGE_TAG ?= bytebucket-scan:local
TRIVY_VERSION ?= 0.76.2
image-scan:
	docker build -f docker/Dockerfile -t $(IMAGE_TAG) .
	docker run --rm \
		-v /var/run/docker.sock:/var/run/docker.sock \
		-v $(HOME)/.cache/trivy:/root/.cache/trivy \
		aquasec/trivy:$(TRIVY_VERSION) image \
		--severity HIGH,CRITICAL \
		--exit-code 1 \
		--ignore-unfixed \
		--scanners vuln,misconfig,secret \
		--image-config-scanners misconfig \
		$(IMAGE_TAG)

clean:
	rm -rf $(DIST_SRC) $(DIST_DST) $(WEB_DIR)/node_modules ./build
