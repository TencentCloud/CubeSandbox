IMAGE_TAG              ?= v0.9.0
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
	$(Q)LUA_BIN=$$(command -v luajit || command -v lua); \
		test -n "$$LUA_BIN" || { echo "error: lua or luajit not installed"; exit 1; }; \
		$$LUA_BIN tests/port_scheme_test.lua && \
		$$LUA_BIN tests/port_scheme_extra_test.lua && \
		$$LUA_BIN tests/routing_test.lua && \
		$$LUA_BIN tests/bootstrap_test.lua && \
		$$LUA_BIN tests/passthrough_test.lua && \
		$$LUA_BIN tests/metrics_test.lua

.PHONY: test-transparent-listen
test-transparent-listen: build
	$(Q)docker run --rm --network none --cap-drop NET_ADMIN --cap-drop NET_RAW \
		--entrypoint bash -v "$(CURDIR)/tests:/tests:ro" \
		$(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH) /tests/transparent_listen_test.sh

.PHONY: test-websocket
test-websocket: test-transparent-listen
	$(Q)docker run --rm --entrypoint bash \
		-v "$(CURDIR):/workspace:ro" -w /workspace \
		$(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH) tests/websocket_test.sh

# Linux only: load the actual TC programs and install TPROXY rules in a
# disposable network namespace. Never mount host bpffs or use host networking.
.PHONY: test-tproxy
test-tproxy: test-transparent-listen
	$(Q)$(MAKE) -C .. builder-run BUILDER_CMD='cd /workspace/CubeNet/cubevs && make gen && cd /workspace/Cubelet && go test -c -tags tproxy -o /workspace/_output/tproxy-runtime.test ./network/runtime'
	$(Q)docker build $(QUIET) --network host -f tests/Dockerfile.tproxy \
		--build-arg EGRESS_IMAGE=$(IMAGE_LOCAL):$(IMAGE_TAG)-$(ARCH) \
		-t $(IMAGE_LOCAL):tproxy-$(IMAGE_TAG)-$(ARCH) tests
	$(Q)docker run --rm --privileged --network none -e CUBE_TEST_STREAMS \
		-v "$(CURDIR)/../_output/tproxy-runtime.test:/test/runtime.test:ro" \
		-v "$(CURDIR)/tests/tproxy.sh:/test/tproxy.sh:ro" \
		-v "$(CURDIR)/tests/tproxy_fixture.py:/test/tproxy_fixture.py:ro" \
		-v "$(CURDIR)/scripts/cube-egress-iptables-init.sh:/test/cube-egress-iptables-init.sh:ro" \
		$(IMAGE_LOCAL):tproxy-$(IMAGE_TAG)-$(ARCH)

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
