.PHONY: help test test-integration lint fmt vet security check update-equivalent-checks-cases check-equivalent-checks-cases

# openfga/language commit to copy the shared equivalent-checks cases from
LANGUAGE_REF ?= 510fcdeb5cffdf505f3bf89fb274126669bcf036
EQUIVALENT_CHECKS_CASES_URL = https://raw.githubusercontent.com/openfga/language/$(LANGUAGE_REF)/tests/data/equivalent-checks-cases.json
EQUIVALENT_CHECKS_CASES = client/testdata/equivalent-checks-cases.json

help: ## Show this help message
	@echo 'Usage: make [target]'
	@echo ''
	@echo 'Available targets:'
	@awk 'BEGIN {FS = ":.*?## "}; /^[a-zA-Z_-]+:.*?## / {printf "  %-20s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

test: ## Run all unit tests
	go test -race -coverprofile=coverage.txt -covermode=atomic -v ./...

test-integration: ## Run integration tests (requires Docker)
	cd tests/integration && go test -race -v -tags integration -timeout 120s ./...

fmt: ## Run code formatting
	gofmt -w .

vet: ## Run static code analysis
	go vet ./...

lint: vet fmt ## Run linting/formatting tools
	golangci-lint run

security: ## Run security scans
	gosec ./...
	govulncheck ./...

check: fmt lint test security ## Run all checks: formatting, linting, tests, and security

# Both download to a temporary file first, so a failed download can't leave a partial file
# behind or be compared as if it were complete.
update-equivalent-checks-cases: ## Copy the shared equivalent-checks cases from openfga/language (make update-equivalent-checks-cases LANGUAGE_REF=<commit>)
	curl -fsSL $(EQUIVALENT_CHECKS_CASES_URL) -o $(EQUIVALENT_CHECKS_CASES).tmp && mv $(EQUIVALENT_CHECKS_CASES).tmp $(EQUIVALENT_CHECKS_CASES) || { rm -f $(EQUIVALENT_CHECKS_CASES).tmp; exit 1; }

check-equivalent-checks-cases: ## Check that the equivalent-checks cases match openfga/language at LANGUAGE_REF
	tmp=$$(mktemp) && trap 'rm -f "$$tmp"' EXIT && curl -fsSL $(EQUIVALENT_CHECKS_CASES_URL) -o "$$tmp" && diff -q "$$tmp" $(EQUIVALENT_CHECKS_CASES)
