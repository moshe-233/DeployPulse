SHELL := /usr/bin/env bash
.PHONY: build vet test race thin-client-check hooks-test infra-test validate-contracts verify-local docker-integration image-verify compose-up compose-down bench drill drill-matrix clean

GO ?= go
PYTHON ?= python3
BIN_DIR ?= bin
VALIDATION_VENV ?= /tmp/deploypulse-stage2-validation
DEMO_IMAGE ?= deploypulse/demo:verify
DEMO_SINGLE_STAGE_IMAGE ?= deploypulse/demo:single-stage-baseline

build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -trimpath -o $(BIN_DIR)/deploypulsed ./cmd/deploypulsed
	$(GO) build -trimpath -o $(BIN_DIR)/deploypulse ./cmd/deploypulse
	cd demo-app && CGO_ENABLED=0 $(GO) build -trimpath -o ../$(BIN_DIR)/demo-app main.go faults.go metrics.go

vet:
	$(GO) vet ./...

test:
	$(GO) test -count=1 ./...

race:
	$(GO) test -v -race -count=1 ./...

thin-client-check:
	@deps="$$($(GO) list -deps ./cmd/deploypulse | grep -E 'moby|sqlite|internal/store|internal/docker|internal/deploy' || true)"; \
	if [ -n "$$deps" ]; then \
		echo "ERROR: cmd/deploypulse must stay an HTTP thin client, found forbidden deps:" >&2; \
		echo "$$deps" >&2; \
		exit 1; \
	fi
	@echo "thin-client-check: OK"

hooks-test:
	$(PYTHON) .githooks/tests/test_pre_commit.py -v

infra-test:
	$(PYTHON) -m unittest discover -s deploy/nginx/tests -v
	$(PYTHON) -m unittest discover -s deploy/prometheus/tests -v
	$(PYTHON) -m unittest discover -s deploy/grafana/tests -v
	$(PYTHON) scripts/bench_zero_502.py --self-test

validate-contracts:
	@if ! "$(VALIDATION_VENV)/bin/python" -c "import jsonschema, yaml, openapi_spec_validator" >/dev/null 2>&1; then \
		if command -v uv >/dev/null 2>&1; then \
			uv venv --allow-existing "$(VALIDATION_VENV)"; \
			uv pip install --python "$(VALIDATION_VENV)/bin/python" -r contracts/requirements-validation.txt; \
		else \
			$(PYTHON) -m venv "$(VALIDATION_VENV)"; \
			"$(VALIDATION_VENV)/bin/pip" install -r contracts/requirements-validation.txt; \
		fi; \
	fi
	"$(VALIDATION_VENV)/bin/python" scripts/validate_contracts.py
	"$(VALIDATION_VENV)/bin/python" -m unittest discover -s contracts/tests -v
	$(PYTHON) scripts/generate_wire.py --check

verify-local: vet build thin-client-check race hooks-test validate-contracts infra-test clean

docker-integration:
	DEPLOYPULSE_DOCKER_INTEGRATION=1 $(GO) test -v -race -count=1 -tags=docker_integration ./internal/docker/...

image-verify:
	@set -euo pipefail; \
	docker build -t "$(DEMO_IMAGE)" demo-app; \
	tmp_df="$$(mktemp)"; \
	trap 'rm -f "$$tmp_df"' EXIT; \
	printf 'FROM golang:1.27.4-alpine\nWORKDIR /src\nCOPY main.go faults.go metrics.go ./\nRUN CGO_ENABLED=0 GOOS=linux GOTOOLCHAIN=local go build -trimpath -o /demo-app main.go faults.go metrics.go\nEXPOSE 8080\nENTRYPOINT ["/demo-app"]\n' > "$$tmp_df"; \
	docker build -f "$$tmp_df" -t "$(DEMO_SINGLE_STAGE_IMAGE)" demo-app; \
	multi_size="$$(docker image inspect "$(DEMO_IMAGE)" --format '{{.Size}}')"; \
	single_size="$$(docker image inspect "$(DEMO_SINGLE_STAGE_IMAGE)" --format '{{.Size}}')"; \
	multi_id="$$(docker image inspect "$(DEMO_IMAGE)" --format '{{.Id}}')"; \
	echo "multi_stage_id=$$multi_id multi_stage_bytes=$$multi_size single_stage_bytes=$$single_size"; \
	$(PYTHON) -c "import sys; m=int(sys.argv[1]); s=int(sys.argv[2]); red=(1.0 - m/s)*100.0; print(f'multi_mib={m/1048576:.2f} single_mib={s/1048576:.2f} reduction_pct={red:.2f}%'); assert m <= 30*1024*1024, f'multi-stage image exceeds 30 MiB: {m}'; assert red >= 90.0, f'reduction below 90%: {red:.2f}%'" "$$multi_size" "$$single_size"; \
	docker image rm "$(DEMO_SINGLE_STAGE_IMAGE)" >/dev/null

compose-up:
	$(PYTHON) deploy/nginx/prepare-runtime.py --apply
	docker compose -f deploy/docker-compose.yml up -d

compose-down:
	docker compose -f deploy/docker-compose.yml down

bench:
	$(PYTHON) scripts/bench_zero_502.py

drill:
	bash scripts/e2e_drill.sh

drill-matrix:
	bash scripts/e2e_matrix_drill.sh

clean:
	rm -rf $(BIN_DIR)
