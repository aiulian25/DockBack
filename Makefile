# DockBack — build, test, and security-scan gates (Security.md §2/§5, PLAN §10.2).
#
# `make scan` runs the full gate: image CVEs (Trivy + Grype), Dockerfile lint
# (Hadolint), Go vulns (govulncheck), frontend prod-dep advisories (npm audit),
# and writes an SBOM (Syft). External scanners run via their official Docker
# images (only Docker is required) and scan a `docker save` tar — no Docker
# socket is mounted into the scanners.

IMAGE   ?= dockback:latest
VERSION ?= dev
DIST    ?= dist
IMG_TAR := $(DIST)/image.tar
SBOM    := $(DIST)/sbom.spdx.json
SBOM_OUT := $(DIST)/syft-out

# The scanners, each pinned to a release and its digest. They decide whether a
# release may ship, and Syft writes the SBOM the release workflow signs as the
# image's attestation, so a moved `latest` tag must not be able to change what
# runs (hosted finding acf_c34e8096d35fd0c3a5fca0ff5f987000). Renovate bumps
# the tag and the digest together (renovate.json5).
TRIVY_IMAGE    ?= aquasec/trivy:0.77.0@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36
GRYPE_IMAGE    ?= anchore/grype:v0.124.0@sha256:4a04a5aa499cf7b31034a7a64adc098d642ab35b76535db878503dfacf8e9a77
SYFT_IMAGE     ?= anchore/syft:v1.58.0@sha256:1be4f32a53fdf0e20751603b88a26853044648089a017cc5cad7f5778a9fda03
HADOLINT_IMAGE ?= hadolint/hadolint:v2.17.0@sha256:fcfb13bca1f605f3eb57d6afe57feb3451d1d4cbdfee1d3bdeeb3e7275b0f569
GOVULN         ?= golang.org/x/vuln/cmd/govulncheck@v1.9.0

DOCKER_RUN := docker run --rm

# Supply-chain signing (PLAN §10.3, DBC-014). A release is signed keyless by
# .github/workflows/release.yml, as that workflow at the release's tag, and
# `verify-image` accepts that one signer and no other, for an image named by its
# digest. scripts/verify-image.sh holds what a DockBack release is and why each
# part is checked whole. Releases up to v2.37.0 were published before that
# workflow was and carry no signature.
#
#   make verify-image RELEASE_TAG=v1.2.3 IMAGE_DIGEST=sha256:…
#
# The recipes read these from the environment, not from the command text, so a
# value is never parsed by the shell.
RELEASE_TAG  ?=
IMAGE_DIGEST ?=
IMAGE_REF    ?=
export RELEASE_TAG IMAGE_DIGEST IMAGE_REF

.PHONY: all build test scan scan-dockerfile scan-go scan-npm scan-image sbom save ci clean e2e failure-matrix data-proof-matrix operations-matrix operations-journeys security-matrix security-evidence sign verify-image release-identity

all: build

## build: build the app image (no compose / .env needed — CI-friendly).
build:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

## test: frontend tests + build, then Go unit tests.
test:
	sh scripts/check-recover-copy.sh
	sh scripts/test-verify-image.sh
	sh scripts/test-failure-matrix.sh
	# The UI is built FIRST: internal/web embeds its output, so in a fresh
	# clone (where that output is not committed) the Go packages do not
	# compile until it exists.
	cd frontend && npm ci && npm run test && npm run build
	# -tags testhooks: the audit tamper helpers are excluded from the shipped
	# binary and compiled only for the tests that prove the beacon catches a
	# rewritten trail. Without the tag those tests do not build.
	GOFLAGS=-mod=mod go test -tags testhooks ./...

# Save the current image to a tar so the scanners can read it socket-free.
save:
	@mkdir -p $(DIST)
	docker save $(IMAGE) -o $(IMG_TAR)

## scan: run every security gate; any finding fails the build.
scan: scan-dockerfile scan-go scan-npm scan-image sbom
	@echo "✓ all security scans passed"

## scan-dockerfile: Hadolint (fails on error-level findings).
scan-dockerfile:
	@echo "▶ hadolint (Dockerfile)"
	$(DOCKER_RUN) -i $(HADOLINT_IMAGE) hadolint --failure-threshold error - < Dockerfile

## scan-go: govulncheck — reachable vulns in Go modules (allowlist for no-fix advisories).
scan-go:
	@echo "▶ govulncheck wrapper contract"
	sh scripts/test-govulncheck.sh
	@echo "▶ govulncheck (Go)"
	GOVULN=$(GOVULN) sh scripts/govulncheck.sh

## scan-npm: npm audit on production frontend deps (high+ fails).
scan-npm:
	@echo "▶ npm audit (frontend, prod deps)"
	cd frontend && npm audit --omit=dev --audit-level=high

## scan-image: Trivy + Grype CVE scan of the built image (HIGH/CRITICAL, fixable).
scan-image: save
	@echo "▶ trivy (image CVEs)"
	$(DOCKER_RUN) -v $(PWD)/$(DIST):/dist:ro -v $(PWD)/.trivyignore:/.trivyignore:ro $(TRIVY_IMAGE) image \
		--input /dist/$(notdir $(IMG_TAR)) --ignorefile /.trivyignore \
		--exit-code 1 --severity HIGH,CRITICAL --ignore-unfixed
	@echo "▶ grype (image CVEs)"
	$(DOCKER_RUN) -v $(PWD)/$(DIST):/dist:ro -v $(PWD)/.grype.yaml:/.grype.yaml:ro $(GRYPE_IMAGE) \
		--config /.grype.yaml docker-archive:/dist/$(notdir $(IMG_TAR)) --fail-on high --only-fixed

## sbom: write an SPDX SBOM with Syft. It reads the image read-only and writes
## only into a folder of its own, so it can change nothing else the release uses.
sbom: save
	@echo "▶ syft (SBOM → $(SBOM))"
	@rm -rf $(SBOM_OUT) && mkdir -p $(SBOM_OUT)
	$(DOCKER_RUN) -v $(PWD)/$(IMG_TAR):/in/$(notdir $(IMG_TAR)):ro -v $(PWD)/$(SBOM_OUT):/out $(SYFT_IMAGE) \
		docker-archive:/in/$(notdir $(IMG_TAR)) -o spdx-json=/out/$(notdir $(SBOM))
	mv $(SBOM_OUT)/$(notdir $(SBOM)) $(SBOM)
	@rm -rf $(SBOM_OUT)
	@echo "  wrote $(SBOM)"

## e2e: end-to-end DR drill — backup -> verify -> restore on a throwaway stack (§9.4).
e2e:
	bash scripts/e2e.sh

## failure-matrix: the failure cases of the drill, on Docker daemons that exist only
## for the run. Starts privileged docker-in-docker containers and removes them.
failure-matrix:
	bash scripts/failure-matrix.sh

## data-proof-matrix: what a destination holds once the catalog is gone, with fixtures
## made by tagged releases, and what each kind of restore does with files it did not
## expect. Runs on the same throwaway daemons, and needs the release tags fetched.
data-proof-matrix:
	bash scripts/failure-matrix.sh data-proof

## operations-matrix: the tabs of one signed-in browser walk journeys against the
## stack — a lost answer, a tab cut off, a stale tab, a node that stops answering —
## and each row compares what the tabs showed with what the server recorded. Runs on
## the same throwaway daemons, which also pull the browser's image.
operations-matrix:
	bash scripts/failure-matrix.sh operations

## operations-journeys: the scheduling and operations journeys that need no Docker
## daemon, under the race detector: the server behind a loopback socket, fake daemons
## on loopback sockets of their own, and a clock the journey steps. The clock-change
## journeys follow the zone the process runs in, so they run once per zone.
OPERATIONS_ZONES ?= America/New_York Europe/London Europe/Berlin Australia/Lord_Howe Africa/Cairo America/Santiago UTC
OPERATIONS_JOURNEYS = DOCKBACK_OPERATIONS_JOURNEYS=1 GOFLAGS=-mod=mod go test -race -tags testhooks -count=1 ./internal/api
operations-journeys:
	@failed=0; \
	$(OPERATIONS_JOURNEYS) -run '^TestJourney' -skip 'AChangedHour' || failed=1; \
	for zone in $(OPERATIONS_ZONES); do \
		echo "== clock changes of $$zone =="; \
		TZ=$$zone $(OPERATIONS_JOURNEYS) -run '^TestJourney.*AChangedHour' || failed=1; \
	done; \
	exit $$failed

## security-matrix: the stack the repository ships, asked what the audit read in the
## source: the limits and the networks it runs on, forwarded headers behind two reverse
## proxies, what each helper container is given, a delete list changed at a
## destination, and a passkey in a browser. Runs on the same throwaway daemons, which
## also pull the browser's image and a reverse proxy's.
security-matrix:
	bash scripts/failure-matrix.sh security

## security-evidence: every route the server registers, asked for with no credential,
## with each kind of bad one and with each token scope, under the race detector.
## Needs no Docker daemon.
security-evidence:
	GOFLAGS=-mod=mod go test -race -tags testhooks -count=1 -run '^TestAccess' ./internal/api

## sign: cosign keyless-sign a pushed image, IMAGE_REF=name@sha256:… (the release workflow runs this).
sign:
	@case "$$IMAGE_REF" in \
		*@sha256:?*) ;; \
		*) echo "✗ IMAGE_REF=name@sha256:… is required: a tag can be moved after it was signed" >&2; exit 2 ;; \
	esac
	cosign sign --yes "$$IMAGE_REF"

## verify-image: check that RELEASE_TAG's image at IMAGE_DIGEST is DockBack's own release (consumers).
verify-image:
	@sh scripts/verify-image.sh

## release-identity: print the one signer verify-image accepts for RELEASE_TAG.
release-identity:
	@sh scripts/verify-image.sh --print-identity

## ci: full pipeline — test, build, scan.
ci: test build scan

## clean: remove scan artifacts.
clean:
	rm -rf $(DIST)
