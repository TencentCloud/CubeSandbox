IMAGE_TAG              ?= v1.0.0-rc2
IMAGE_LOCAL            := cube-egress
CUBE_VERSION           ?= $(IMAGE_TAG)
CUBE_COMMIT            ?= $(shell git rev-parse HEAD | cut -c1-8)
CUBE_BUILD_TIME        ?= $(shell date +'%Y%m%d')

# Target architecture; defaults to the host architecture.
# Override with: make build ARCH=amd64  or  make build ARCH=arm64
ARCH ?= $(shell uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')

IMAGES := \
	cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/cube-egress \
	cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-egress \
	#

ifeq ($(V),1)
	Q =
	msg =
	QUIET =
else
	Q = @
	msg = @printf '  %-8s %s%s\n'					\
		      "$(1)"						\
		      "$(patsubst $(abspath $(OUTPUT))/%,%,$(2))"	\
		      "$(if $(3), $(3))";
	QUIET = -q
	MAKEFLAGS += --no-print-directory
endif

.PHONY: test-lua
test-lua:
	$(Q)command -v luajit >/dev/null || { echo "error: luajit is required; CubeEgress Lua uses LuaJIT FFI"; exit 1; }; \
		luajit tests/port_scheme_test.lua && \
		luajit tests/port_scheme_extra_test.lua && \
		luajit tests/metrics_test.lua && \
		luajit tests/bpf_session_test.lua && \
		luajit tests/bpf_seccomp_filter_test.lua && \
		luajit tests/l3_fallback_test.lua && \
		luajit tests/audit_reason_test.lua && \
		luajit tests/bootstrap_reload_test.lua && \
		luajit tests/path_match_security_test.lua

.PHONY: test-lua-bpf
test-lua-bpf:
	$(Q)command -v luajit >/dev/null || { echo "error: luajit is required; CubeEgress Lua uses LuaJIT FFI"; exit 1; }; \
		if CUBE_EGRESS_REQUIRE_BPF=1 luajit tests/bpf_session_map_test.lua && \
		   CUBE_EGRESS_REQUIRE_BPF=1 luajit tests/bpf_seccomp_test.lua; then \
			:; \
		elif [ "$$(id -u)" -ne 0 ] && sudo -n true >/dev/null 2>&1; then \
			sudo -E env PATH="$$PATH" CUBE_EGRESS_REQUIRE_BPF=1 luajit tests/bpf_session_map_test.lua && \
			sudo -E env PATH="$$PATH" CUBE_EGRESS_REQUIRE_BPF=1 luajit tests/bpf_seccomp_test.lua; \
		else \
			echo "error: bpf map/seccomp tests require BPF_MAP_CREATE privileges"; \
			exit 1; \
		fi

.PHONY: test-websocket
test-websocket: build
	$(Q)docker run --rm --entrypoint bash \
		--cap-add=SYS_ADMIN \
		-v "$(CURDIR):/workspace:ro" -w /workspace \
		$(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH) tests/websocket_test.sh

.PHONY: build
build:
	$(call msg,BUILD IMAGE $(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH))
	$(Q)docker build --rm $(QUIET) --network host \
		--platform linux/$(ARCH) \
		--build-arg CUBE_VERSION=$(CUBE_VERSION) \
		--build-arg CUBE_COMMIT=$(CUBE_COMMIT) \
		--build-arg CUBE_BUILD_TIME=$(CUBE_BUILD_TIME) \
		-t $(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH) \
		.

# Push the architecture-specific image to all registries.
# Run `make push` on an amd64 host, then again on an arm64 host.
.PHONY: push
push: $(IMAGES)

$(IMAGES):
	$(call msg,TAG and PUSH $@:$(IMAGE_TAG)-$(ARCH))
	$(Q)docker tag $(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH) $@:$(IMAGE_TAG)-$(ARCH)
	$(Q)docker push $(QUIET) $@:$(IMAGE_TAG)-$(ARCH)

# Create and push multi-arch manifest lists for $(IMAGE_TAG) and `latest`.
# Requires both amd64 and arm64 images to have been pushed to all registries first.
.PHONY: manifest
manifest:
	$(Q)for image in $(IMAGES); do \
		for tag in $(IMAGE_TAG) latest; do \
			docker manifest create $$image:$$tag \
				$$image:$(IMAGE_TAG)-amd64 \
				$$image:$(IMAGE_TAG)-arm64; \
			docker manifest push $$image:$$tag; \
			docker manifest rm $$image:$$tag; \
		done; \
	done
