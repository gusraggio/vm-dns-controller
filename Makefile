ROOT := $(shell dirname $(realpath $(lastword $(MAKEFILE_LIST))))

MK_HOST_ARCH ?= $(shell uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
export MK_HOST_ARCH

MK_REPO_ID := $(shell echo -n "$(ROOT)$$(cat /etc/machine-id 2>/dev/null)" | sha256sum | cut -c1-8)
export MK_REPO_ID

MK_DOCKER_PROGRESS ?= plain
export MK_DOCKER_PROGRESS

MK_DOCKER_PULL ?= --pull
export MK_DOCKER_PULL

DOCKER_BUILDKIT := 1
export DOCKER_BUILDKIT

ifdef CI
  BOLD  :=
  CYAN  :=
  RESET :=
else
  BOLD  := \033[1m
  CYAN  := \033[36m
  RESET := \033[0m
endif

BANNER = @printf "$(BOLD)$(CYAN)[target: $@]$(RESET)\n"

DOCKER_BUILD = docker build $(MK_DOCKER_PULL) \
    --progress=$(MK_DOCKER_PROGRESS) \
    --build-arg MK_REPO_ID \
    --build-arg MK_HOST_ARCH \
    -f $(ROOT)/Dockerfile $(ROOT)

.DEFAULT_GOAL := ci

.PHONY: build validate validate-ci test test-envtest package ci gen-version-env clean clean-all run-controller

# ---- gen-version-env ----
gen-version-env:
	@bash $(ROOT)/scripts/version > /dev/null

# ---- build ----
$(ROOT)/bin:
	@mkdir -p $@

build: gen-version-env | $(ROOT)/bin
	$(BANNER)
	$(DOCKER_BUILD) --target build-output \
	    --output type=local,dest=$(ROOT)

# ---- validate ----
validate: gen-version-env
	$(BANNER)
	$(DOCKER_BUILD) --target validate

# ---- validate-ci ----
validate-ci: gen-version-env
	$(BANNER)
	$(DOCKER_BUILD) --target validate-ci

# ---- test ----
test: gen-version-env
	$(BANNER)
	$(DOCKER_BUILD) --target test

# ---- test-envtest ----
test-envtest: gen-version-env
	$(BANNER)
	$(DOCKER_BUILD) --target test-envtest

# ---- package ----
package: build
	$(BANNER)
	ARCH=$(MK_HOST_ARCH) $(ROOT)/scripts/package

# ---- ci ----
ci: validate validate-ci build test

# ---- clean ----
clean:
	$(BANNER)
	@rm -rf $(ROOT)/bin
	@rm -f $(ROOT)/scripts/.version_env

clean-all: clean
	$(BANNER)

##@ Local Run

run-controller: ## Run the controller from your host.
	go run ./cmd/controller $(ARGS)
