.PHONY: test lint

test:
	go test -race ./...

# `make lint`: golangci-lint with the `crap` linter (github.com/better-than-yours/craplint, threshold in .golangci.yaml).
#   CRAP_SCOPE=all      every file (default)       CRAP_SCOPE=touched  files changed since merge-base with BASE
#   CRAP=error          CRAP issues fail (default)  CRAP=warn           CRAP issues print, exit 0
CRAP_SCOPE ?= all
CRAP ?= error
BASE ?= main
GO_FILES := $(sort $(wildcard $(shell git ls-files -co --exclude-standard '*.go')))
GO_SOURCES := $(GO_FILES) go.mod go.sum coverage.files.out
# Stamp of the existing Go file set, rewritten only when it changes, so deleting a file also invalidates coverage.out.
$(shell printf '%s\n' '$(GO_FILES)' | cmp -s - coverage.files.out 2>/dev/null || printf '%s\n' '$(GO_FILES)' > coverage.files.out)
LINT_SCOPE := $(if $(filter touched,$(CRAP_SCOPE)),--new-from-merge-base=$(BASE) --whole-files)

bin/custom-gcl: .custom-gcl.yml
	golangci-lint custom

# Rebuilt only when a Go file changed; a failing suite leaves no profile behind.
coverage.out: $(GO_SOURCES)
	go test ./... -coverprofile=coverage.tmp.out
	mv coverage.tmp.out coverage.out

lint: bin/custom-gcl coverage.out
ifeq ($(CRAP),warn)
	./bin/custom-gcl run --disable crap $(LINT_SCOPE)
	./bin/custom-gcl run --enable-only crap --issues-exit-code 0 $(LINT_SCOPE)
else
	./bin/custom-gcl run $(LINT_SCOPE)
endif
