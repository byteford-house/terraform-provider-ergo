GO ?= go

.PHONY: default build vet fmt test testacc docs

default: build

build:
	$(GO) build ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -s -w -e .

# Unit tests; the acceptance tests skip themselves without TF_ACC.
test:
	$(GO) test ./...

# Acceptance tests against a throwaway ghcr.io/ergochat/ergo container with the
# HTTP API enabled (needs Docker and a terraform CLI). The container is removed
# afterwards.
testacc:
	GO=$(GO) bash scripts/testacc.sh

# Regenerate docs/ from the provider schema, templates/ and examples/ (needs
# network for the tool and a terraform CLI on PATH). Commit the result.
docs:
	$(GO) run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@v0.25.0 generate --provider-name ergo
