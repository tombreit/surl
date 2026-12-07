# surl — a tiny, self-hostable URL shortener.
#
# Requires: Go 1.26+. Nothing else.

BIN     := surl
DATA    := ./data

.PHONY: help
help:
	@echo "build             compile the binary"
	@echo "run               run locally; sign in with a local account (surl admin add)"
	@echo "check             everything the commit hook runs: fmt-check vet tidy-check test check-docs-assets"
	@echo "fmt               format all Go files (gofmt -w)"
	@echo "fmt-check         fail if any Go file is not gofmt-formatted"
	@echo "vet               go vet"
	@echo "tidy-check        fail if go.mod or go.sum need 'go mod tidy'"
	@echo "test              run the test suite"
	@echo "lint              staticcheck, optional and not part of the hook"
	@echo "hooks             create .venv/ with pre-commit and install the git hook"
	@echo "outdated          list newer Go patch releases and module versions"
	@echo "upgrade           raise them, tidy, then run check and vulncheck"
	@echo "vulncheck         govulncheck: known vulnerabilities surl's code can reach"
	@echo "migration         scaffold a new migration file  (name=...)"
	@echo "check-migrations  fail if schema.sql and migrations/ have drifted"
	@echo "migration-sums    record the checksums of migrations/ after adding one"
	@echo "docs-assets       copy the stylesheet and fonts into docs/ for the project site"
	@echo "check-docs-assets fail if docs/ holds an outdated copy of them"
	@echo "image             build the container image"
	@echo "image-run         run the built image, database on a volume"
	@echo "clean             remove the binary and the local database"

# Go records the version and commit itself when it builds inside a git
# checkout — see `go version -m surl` — so this is a plain go build.
# CGO_ENABLED=0 is what makes the binary static, which the scratch image needs.
.PHONY: build
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BIN) ./cmd/surl

# go run records no version control information, so the commit for the footer
# link is handed over by hand. The container build below needs it for the same
# reason: its build context has no .git.
COMMIT := $(shell git rev-parse HEAD 2>/dev/null)

# Local development. Without directory settings only local accounts can sign
# in, so create one first:
#   SURL_DATA_DIR=./data go run ./cmd/surl admin add <you>
# A .env that points at the directory is read too, and then it works as well.
.PHONY: run
run:
	SURL_LISTEN=127.0.0.1:8080 \
	SURL_BASE_URL=http://127.0.0.1:8080 \
	SURL_SECURE_COOKIES=0 \
	SURL_DATA_DIR=$(DATA) \
	SURL_LOG_LEVEL=debug \
	go run -ldflags="-X main.commit=$(COMMIT)" ./cmd/surl serve

# --- checks -----------------------------------------------------------------
#
# Each check is its own target so the commit hook (.pre-commit-config.yaml)
# can name the one that failed. `make check` runs the same set by hand. Only
# the Go toolchain is needed for any of them.

.PHONY: check
check: fmt-check vet tidy-check test check-docs-assets

# Go files of this module only: like `go build ./...`, skip directories that
# start with a dot — .git, and .venv/, where pip-installed packages may carry
# Go files of their own.
GOFILES = find . -name '*.go' -not -path '*/.*/*'

.PHONY: fmt
fmt:
	$(GOFILES) -exec gofmt -w {} +

# gofmt -l lists unformatted files but exits 0 either way, so the list has to
# be turned into a failure by hand.
.PHONY: fmt-check
fmt-check:
	@unformatted=$$($(GOFILES) -exec gofmt -l {} +); \
	if [ -n "$$unformatted" ]; then \
		echo "not gofmt-formatted (run: make fmt):"; echo "$$unformatted"; exit 1; \
	fi

.PHONY: vet
vet:
	go vet ./...

# Exits non-zero, with the diff, when go.mod or go.sum would change.
.PHONY: tidy-check
tidy-check:
	go mod tidy -diff

.PHONY: test
test:
	go test ./...

# Optional. staticcheck is the one linter beyond go vet worth its keep; it is
# run through `go run ... @version`, which touches neither go.mod nor go.sum.
STATICCHECK_VERSION := v0.8.1
.PHONY: lint
lint:
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

# The commit hook. pre-commit (pre-commit.com) lives in a project-local
# virtualenv, so nothing is installed globally; .venv/ is gitignored.
.PHONY: hooks
hooks:
	python3 -m venv .venv
	.venv/bin/pip install --quiet --upgrade pre-commit
	.venv/bin/pre-commit install --install-hooks

# --- dependencies -----------------------------------------------------------
#
# The Go toolchain's answer to `npm outdated`, `npm update` and `npm audit`.
# Only minor and patch versions move. A new major version of a module is a new
# import path, so an edit to the code; a new minor release of Go (1.26 -> 1.27)
# also needs the golang:1.26 tag in the Containerfile changed. Both stay manual.
# Whatever moves reaches production only with a rebuilt image (make image).

# The modules whose packages are compiled into surl. `go list -m -u all` would
# also list modules that only other modules' tests use, which never ship.
BUILD_MODULES = go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}{{end}}{{end}}' ./... | sort -u

# Read-only. go@patch is the newest release of the Go minor version that
# go.mod names, go@latest the newest release of all.
.PHONY: outdated
outdated:
	@have=$$(go list -m -f '{{.GoVersion}}'); \
	patch=$$(go list -m -f '{{.Version}}' go@patch); \
	latest=$$(go list -m -f '{{.Version}}' go@latest); \
	minor=$$(echo "$$have" | cut -d. -f1,2); \
	if [ "$$have" = "$$patch" ]; then echo "go $$have: current"; \
	else echo "go $$have -> $$patch"; fi; \
	case "$$latest" in "$$minor".*) ;; \
	*) echo "   go $$latest is out too: a new minor, raised by hand in go.mod and the Containerfile";; \
	esac
	@updates=$$(go list -m -u -f '{{if .Update}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}' $$($(BUILD_MODULES))); \
	if [ -n "$$updates" ]; then echo "$$updates"; else echo "modules: all current"; fi

# go get go@patch raises go.mod's go line to that release. The golang image
# builds with GOTOOLCHAIN=local, so a stale cached base image then fails the
# build instead of shipping the old standard library. go get -u ./... moves
# every module that surl's packages use to its newest minor or patch version.
.PHONY: upgrade
upgrade:
	go get go@patch
	go get -u ./...
	go mod tidy
	@git --no-pager diff --stat go.mod go.sum
	@$(MAKE) --no-print-directory check vulncheck

# The Go team's vulnerability scanner. It reports only what surl's code can
# actually reach, in the modules and in the standard library. It runs under the
# Go release go.mod names, which is the oldest one the image can be built with,
# so the standard library it judges is the one that ships, not whatever newer
# Go is installed here (Go fetches that release once and caches it). Not part
# of the commit hook: it needs the network, and its answer changes without any
# change to the code.
GOVULNCHECK_VERSION := v1.10.0
.PHONY: vulncheck
vulncheck:
	GOTOOLCHAIN=go$$(go list -m -f '{{.GoVersion}}') \
		go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# --- migrations -------------------------------------------------------------
#
# You edit schema.sql first, then write the migration by hand. No tool
# generates one from the other; a test proves they agree.
#
#     make migration name=add_notes    # creates internal/store/migrations/<utc timestamp>_add_notes.sql
#     make check-migrations            # lists what the migration still has to do
#     make migration-sums              # freezes the file once it is right
#
# check-migrations replays migrations/ into one throwaway SQLite database, loads
# schema.sql into another, and compares the two. The failure output is the
# to-do list for the migration. When ALTER TABLE cannot express a change (drop
# a column, change a type or constraint), copy the table-rebuild pattern from
# an existing migration.

MIGRATIONS := internal/store/migrations

.PHONY: migration
migration:
ifndef name
	$(error usage: make migration name=add_something)
endif
	$(eval file := $(MIGRATIONS)/$(shell date -u +%Y%m%d%H%M%S)_$(name).sql)
	@printf -- '-- %s\n--\n-- Written by hand. Say what changes and why; schema.sql is the target.\n\n' "$(name)" > $(file)
	@echo "created $(file)"
	@echo
	@echo "Write the SQL, then: make check-migrations && make migration-sums"

# The equivalent of Django's `makemigrations --check`.
.PHONY: check-migrations
check-migrations:
	go test ./internal/store -run 'TestMigrationsMatchSchema|TestShippedMigrationsAreFrozen'

# Records the checksum of every migration. The test above refuses a shipped
# file that was edited afterwards, and this is how a new one gets recorded.
.PHONY: migration-sums
migration-sums:
	cd $(MIGRATIONS) && sha256sum *.sql > SUMS

# --- project site ------------------------------------------------------------
#
# docs/ is served as it is by GitHub Pages, which follows no symlink out of it,
# and go:embed cannot reach into docs/ either. So the site gets copies of the
# application's stylesheet and fonts, and the commit hook refuses a stale copy.

DOCS_ASSETS := surl.css archivo.woff2 archivo-OFL.txt martian-mono.woff2 martian-mono-OFL.txt

.PHONY: docs-assets
docs-assets:
	cd internal/web/static && cp $(DOCS_ASSETS) ../../../docs/

.PHONY: check-docs-assets
check-docs-assets:
	@for f in $(DOCS_ASSETS); do \
		cmp -s internal/web/static/$$f docs/$$f || { echo "docs/$$f differs from internal/web/static/$$f (run: make docs-assets)"; exit 1; }; \
	done

# --- container --------------------------------------------------------------
#
# The image is plain OCI and has no opinion about what runs it. Set OCI=docker
# if that is what you have.

OCI ?= podman

# Without .git in the build context Go cannot stamp the image's binary, so the
# version is passed in. git describe rather than Go's pseudo-version: at a tag
# the two agree, and between tags a short hash is what anyone would look up.
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: image
image:
	$(OCI) build --pull --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t surl:latest .

# Run the built image the way any runtime would, with the database on a volume.
# Nothing here is specific to a host or an orchestrator. Sign in with a local
# account, created with: $(OCI) exec surl /surl admin add <you>
.PHONY: image-run
image-run: image
	-$(OCI) volume create surl-data
	$(OCI) run --rm -it \
		-p 127.0.0.1:8080:8080 \
		-v surl-data:/data \
		-e SURL_BASE_URL=http://127.0.0.1:8080 \
		-e SURL_SECURE_COOKIES=0 \
		--name surl surl:latest

.PHONY: clean
clean:
	rm -f $(BIN)
	rm -rf $(DATA)
