.PHONY: build run test test-ci test-e2e test-g0-eval test-usage-soak test-integration lint fmt fmt-check clean release release-snapshot changelog

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILDDATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS := -s -w \
	-X github.com/crosslink/internal/version.Version=$(VERSION) \
	-X github.com/crosslink/internal/version.Commit=$(COMMIT) \
	-X github.com/crosslink/internal/version.Date=$(BUILDDATE)

build:
	go build -ldflags "$(LDFLAGS)" -o bin/crosslink ./cmd/server

run:
	go run ./cmd/server

# 测试分层（2026-11-20 提速）：默认 `make test` 只跑单元层——重型验收件由
# env 门控自动跳过（BEHAVIOR_G0_EVAL / BEHAVIOR_PERF_TEST / KB_POISON_*）。
# CI（.github/workflows/test.yml）= test-ci + test-e2e，master 另跑 test-g0-eval。
test:
	go test ./...

# CI 口径：禁缓存 + 乱序（失败日志带 -shuffle=<seed> 复现种子）。
test-ci:
	go test -count=1 -shuffle=on -timeout 25m ./internal/... ./pkg/... ./cmd/...

test-e2e:
	go test -count=1 -timeout 10m ./e2e/

# usage WAL soak 件（fsync 停滞恢复/大文件 fsync 吞吐/持续负载台面，
# Windows 本机 ~168s；默认全量测试跳过，CI soak 作业每次 push 必跑）。
test-usage-soak:
	USAGE_SOAK_TEST=1 go test -count=1 -timeout 12m ./internal/handler/

# G0 验收评测（门槛 2/3/4 证据件，默认全量测试跳过）。
test-g0-eval:
	BEHAVIOR_G0_EVAL=1 go test -count=1 -run 'TestG0' -v -timeout 20m ./internal/behavior/

# The integration-tagged tests in internal/dialect, against the throwaway
# PostgreSQL that deployments/docker-compose.test.yaml starts.
test-integration:
	docker compose -f deployments/docker-compose.test.yaml up -d --wait
	go test -tags=integration ./internal/dialect/ -v -timeout 120s
	docker compose -f deployments/docker-compose.test.yaml down -v

lint:
	golangci-lint run

fmt:
	gofmt -w .

fmt-check:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "not gofmt-clean:"; echo "$$unformatted"; exit 1; fi

clean:
	rm -rf bin/ build/

# Release is always performed by CI (tag push triggers .github/workflows/release.yml).
# Locally use `make release-snapshot` to exercise the full goreleaser pipeline
# without publishing anything.
release:
	goreleaser release --clean

release-snapshot:
	# SBOM is skipped locally: syft on Windows can stall for a long time
	# scanning archives (Defender real-time scanning of temp extractions).
	# CI (Linux) generates SBOMs for real releases.
	goreleaser release --snapshot --clean --skip=sbom

# Generate a CHANGELOG.md draft from Conventional Commits (requires git-cliff).
# Review and commit manually before tagging a release.
changelog:
	git-cliff --output CHANGELOG.md

# Bundle the modular OpenAPI spec (docs/api/*) into a single embedded JSON.
# Output goes into the apidoc package so go:embed can pick it up (go:embed
# cannot traverse parent dirs). Commit the output; CI runs spec-check to fail
# if it drifts from the modular source.
SPEC_DIR := docs/api
SPEC_BUNDLE := internal/apidoc/openapi.bundled.json

.PHONY: spec-bundle spec-check

spec-bundle:
	go run ./cmd/merge-spec $(SPEC_DIR) $(SPEC_BUNDLE)

spec-check: spec-bundle
	@git diff --exit-code -- $(SPEC_BUNDLE) || { \
		echo ""; \
		echo "ERROR: $(SPEC_BUNDLE) is stale. Run 'make spec-bundle' and commit the result."; \
		exit 1; }

# Generate the Python SDK from the bundled OpenAPI spec via openapi-generator.
# Requires Java 8+ (openapi-generator-cli is a Java tool) and npx. CI uses the
# openapitools/openapi-generator-cli docker image instead.
SDK_SPEC := internal/apidoc/openapi.bundled.json
SDK_OUT := sdk/python
OPENAPI_GENERATOR_CLI := npx -y @openapitools/openapi-generator-cli@2.7.0

.PHONY: sdk-generate sdk-check

sdk-generate:
	# Run twice so openapi-generator's .openapi-generator/FILES settles cleanly
	# when regenerating over an existing tree instead of drifting by one pass.
	for pass in 1 2; do \
	  $(OPENAPI_GENERATOR_CLI) generate \
	    -i $(SDK_SPEC) \
	    -g python \
	    -o $(SDK_OUT) \
	    --package-name crosslink \
	    --additional-properties=packageName=crosslink,projectName=crosslink-python || exit 1; \
	done
	# Normalize the license to a valid SPDX expression (PEP 639): the generator
	# copies info.license.name verbatim ("Apache 2.0") which modern setuptools
	# rejects; use the SPDX identifier form so `pip install` works.
	sed -i 's/^license = "Apache 2.0"$$/license = "Apache-2.0"/' $(SDK_OUT)/pyproject.toml
	@echo "SDK generated under $(SDK_OUT)/"

sdk-check: sdk-generate
	@git diff --exit-code -- $(SDK_OUT) || { \
		echo ""; \
		echo "ERROR: $(SDK_OUT) is stale. Run 'make sdk-generate' and commit."; \
		exit 1; }
