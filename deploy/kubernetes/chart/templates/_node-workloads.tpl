{{- define "cube.nodeWorkloads" -}}
{{- $compute := .Values.placement.compute.nodeSelector -}}
{{- $list := list -}}
{{- if .Values.bootstrap.pvmHostKernel.enabled -}}
{{- $list = append $list (dict "name" "cube-node-pvm" "namePrefix" (include "cube.nodePvmName" .) "nodeSelector" .Values.placement.pvm.nodeSelector) -}}
{{- end -}}
{{- $list = append $list (dict "name" "cube-node-bootstrap" "namePrefix" (include "cube.nodeBootstrapName" .) "nodeSelector" $compute) -}}
{{- $list = append $list (dict "name" "cube-node-installer" "namePrefix" (include "cube.nodeInstallerName" .) "nodeSelector" $compute) -}}
{{- if eq (include "cube.juicefsEnabled" .) "true" -}}
{{- $list = append $list (dict "name" "cube-juicefs" "namePrefix" (include "cube.juicefsName" .) "nodeSelector" $compute "storageBackend" "jfs") -}}
{{- end -}}
{{- $list = append $list (dict "name" "cube-node" "namePrefix" (include "cube.nodeName" .) "nodeSelector" $compute) -}}
{{- if .Values.observability.enabled -}}
{{- $list = append $list (dict "name" "node-otelcol" "namePrefix" (printf "%s-node-otelcol" (include "cube.fullname" .)) "nodeSelector" $compute) -}}
{{- end -}}
{{- toJson $list -}}
{{- end -}}

{{- define "cube.workload.pvm" }}
    metadata:
      labels:
        {{- include "cube.selectorLabels" . | nindent 8 }}
        app.kubernetes.io/component: cube-node-pvm
      annotations:
        {{- with .Values.cubeNodePvm.podAnnotations }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
    spec:
      serviceAccountName: {{ include "cube.pvmServiceAccountName" . }}
      automountServiceAccountToken: true
      priorityClassName: {{ include "cube.pvmPriorityClassName" . }}
      hostPID: true
      dnsPolicy: ClusterFirst
      terminationGracePeriodSeconds: {{ .Values.cubeNodePvm.terminationGracePeriodSeconds }}
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- include "cube.pvmPlacement" . | nindent 6 }}
      initContainers:
        - name: pvm-host-bootstrap
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.pvmHostBootstrap "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.pvmHostBootstrap.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            {{- include "cube.pvmHostCommonEnv" . | nindent 12 }}
            - name: CUBE_RELEASE
              value: {{ .Release.Name | quote }}
            - name: PVM_KERNEL_RPM_PATH
              value: {{ .Values.bootstrap.pvmHostKernel.package.rpmPath | quote }}
            - name: PVM_KERNEL_META_RPM_PATH
              value: {{ .Values.bootstrap.pvmHostKernel.package.metaRpmPath | quote }}
            - name: PVM_KERNEL_MODULES_RPM_PATH
              value: {{ .Values.bootstrap.pvmHostKernel.package.modulesRpmPath | quote }}
            - name: PVM_KERNEL_DEVEL_RPM_PATH
              value: {{ .Values.bootstrap.pvmHostKernel.package.develRpmPath | quote }}
            - name: PVM_KERNEL_HEADERS_RPM_PATH
              value: {{ .Values.bootstrap.pvmHostKernel.package.headersRpmPath | quote }}
            - name: PVM_KERNEL_DEB_PATH
              value: {{ .Values.bootstrap.pvmHostKernel.package.debPath | quote }}
            - name: PVM_KERNEL_RPM_URL
              value: {{ .Values.bootstrap.pvmHostKernel.package.rpmUrl | quote }}
            - name: PVM_KERNEL_META_RPM_URL
              value: {{ .Values.bootstrap.pvmHostKernel.package.metaRpmUrl | quote }}
            - name: PVM_KERNEL_MODULES_RPM_URL
              value: {{ .Values.bootstrap.pvmHostKernel.package.modulesRpmUrl | quote }}
            - name: PVM_KERNEL_DEVEL_RPM_URL
              value: {{ .Values.bootstrap.pvmHostKernel.package.develRpmUrl | quote }}
            - name: PVM_KERNEL_HEADERS_RPM_URL
              value: {{ .Values.bootstrap.pvmHostKernel.package.headersRpmUrl | quote }}
            - name: PVM_KERNEL_DEB_URL
              value: {{ .Values.bootstrap.pvmHostKernel.package.debUrl | quote }}
            - name: PVM_KERNEL_PACKAGE_SOURCE
              value: {{ .Values.bootstrap.pvmHostKernel.package.source | quote }}
            - name: PVM_KERNEL_UPGRADE_POLICY
              value: {{ .Values.bootstrap.pvmHostKernel.upgradePolicy | default "IfAbsent" | quote }}
            - name: REBOOT_ENABLED
              value: {{ .Values.bootstrap.pvmHostKernel.reboot.enabled | quote }}
            - name: REBOOT_COORDINATED
              value: {{ .Values.bootstrap.pvmHostKernel.reboot.coordinated | quote }}
            - name: LEASE_NAME
              value: {{ .Values.bootstrap.pvmHostKernel.reboot.leaseName | quote }}
            - name: LEASE_TTL_SECONDS
              value: {{ .Values.bootstrap.pvmHostKernel.reboot.leaseTTLSeconds | quote }}
            - name: REBOOT_MAX_COUNT
              value: {{ .Values.bootstrap.pvmHostKernel.reboot.maxCount | quote }}
            - name: STARTUP_GATE_DRAIN_TIMEOUT_SECONDS
              value: {{ .Values.bootstrap.pvmHostKernel.startupGate.drainTimeoutSeconds | quote }}
            - name: STARTUP_GATE_CLEAR_MAINTENANCE
              value: "true"
          volumeMounts:
            {{- include "cube.bootstrapHostVolumeMounts" . | nindent 12 }}
      containers:
        - name: hold-pvm-ready
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.pvmHostBootstrap "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.pvmHostBootstrap.pullPolicy }}
          command: ["/usr/bin/tini", "-s", "--", "/scripts/pvm-startup-gate-reconcile.sh"]
          securityContext:
            seccompProfile:
              type: RuntimeDefault
            allowPrivilegeEscalation: false
            capabilities:
              drop: ["ALL"]
            readOnlyRootFilesystem: true
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            {{- include "cube.pvmHostCommonEnv" . | nindent 12 }}
            # Hold must never clear value=maintenance; only the new init may.
            - name: STARTUP_GATE_CLEAR_MAINTENANCE
              value: "false"
            - name: STARTUP_GATE_RECONCILE_INTERVAL_SECONDS
              value: {{ .Values.bootstrap.pvmHostKernel.startupGate.reconcileIntervalSeconds | quote }}
          volumeMounts:
            {{- include "cube.bootstrapHostVolumeMounts" . | nindent 12 }}
          {{- with .Values.cubeNodePvm.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
      volumes:
        {{- include "cube.bootstrapVolumes" . | nindent 8 }}
{{- end -}}

{{- define "cube.workload.bootstrap" }}
    metadata:
      labels:
        {{- include "cube.selectorLabels" . | nindent 8 }}
        app.kubernetes.io/component: cube-node-bootstrap
      annotations:
        {{- with .Values.cubeNodeBootstrap.podAnnotations }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
    spec:
      serviceAccountName: {{ include "cube.nodeServiceAccountName" . }}
      automountServiceAccountToken: true
      # node-init needs hostPID for nsenter --target 1.
      hostPID: true
      dnsPolicy: ClusterFirst
      terminationGracePeriodSeconds: {{ .Values.cubeNodeBootstrap.terminationGracePeriodSeconds }}
      priorityClassName: {{ include "cube.computePriorityClassName" . }}
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- include "cube.computePlacement" . | nindent 6 }}
      initContainers:
        - name: invalidate-stale-node-prep
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.nodeInit "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.nodeInit.pullPolicy }}
          command: ["/bin/sh", "-ec"]
          args:
            - |
              . /scripts/node-prep-lib.sh
              ready="$(node_prep_ready_path)"
              [ -f "$ready" ] || exit 0
              old_generation="$(sed -n 's/^prep_generation=//p' "$ready")"
              old_node_init="$(sed -n 's/^node_init_enabled=//p' "$ready")"
              old_host_network="$(sed -n 's/^host_network=//p' "$ready")"
              if [ "$old_generation" != "$PREP_GENERATION" ] || [ "$old_node_init" != "$NODE_INIT_ENABLED" ] || [ "${old_host_network:-false}" != "$CUBE_NODE_HOST_NETWORK" ]; then
                invalidate_node_prep_ready
              fi
          env:
            - name: STATE_DIR
              value: {{ .Values.hostPaths.bootstrapState | quote }}
            - name: PREP_GENERATION
              value: {{ .Values.cubeNodeBootstrap.prepGeneration | quote }}
            - name: NODE_INIT_ENABLED
              value: {{ ternary "1" "0" .Values.bootstrap.nodeInit.enabled | quote }}
            - name: CUBE_NODE_HOST_NETWORK
              value: {{ .Values.cubeNode.hostNetwork | quote }}
          volumeMounts:
            - name: bootstrap-state
              mountPath: {{ .Values.hostPaths.bootstrapState }}
        - name: wait-pvm-host
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.nodeInit "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.nodeInit.pullPolicy }}
          command: ["/usr/bin/tini", "-s", "--", "/scripts/wait-pvm-host.sh"]
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: HOST_ROOT
              value: /host
            - name: STATE_DIR
              value: {{ .Values.hostPaths.bootstrapState | quote }}
            - name: PVM_FEATURE_ENABLED
              value: {{ ternary "1" "0" .Values.bootstrap.pvmHostKernel.enabled | quote }}
            - name: CUBE_PVM_ENABLE
              value: {{ ternary "1" "0" .Values.cubeNode.pvmGuestKernel.enabled | quote }}
            - name: ALLOW_PVM_LABEL
              value: cube.tencent.com/allow-pvm-bootstrap
            - name: DESIRED_KERNEL_PATTERN
              value: {{ .Values.bootstrap.pvmHostKernel.desiredKernelPattern | quote }}
            - name: KERNEL_BOOT_ARGS
              value: {{ .Values.bootstrap.pvmHostKernel.bootArgs | quote }}
            - name: WAIT_TIMEOUT_SECONDS
              value: {{ .Values.cubeNodeBootstrap.pvmWaitTimeoutSeconds | default "900" | quote }}
          volumeMounts:
            {{- include "cube.bootstrapHostVolumeMounts" . | nindent 12 }}
        {{- if .Values.bootstrap.nodeInit.enabled }}
        - name: cube-node-init
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.nodeInit "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.nodeInit.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            - name: HOST_ROOT
              value: /host
            - name: STATE_DIR
              value: {{ .Values.hostPaths.bootstrapState | quote }}
            - name: NODE_INIT_ENABLED
              value: "1"
            - name: PVM_ENABLED
              value: {{ ternary "1" "0" .Values.bootstrap.pvmHostKernel.enabled | quote }}
            - name: SKIP_IF_NODE_PREP_READY
              value: "true"
            - name: DATA_CUBELET
              value: {{ .Values.hostPaths.dataCubelet | quote }}
            - name: REQUIRE_KVM
              value: {{ .Values.bootstrap.nodeInit.requireKVM | quote }}
            - name: REQUIRE_XFS
              value: {{ .Values.bootstrap.nodeInit.requireXFS | quote }}
            - name: CHMOD_KVM
              value: {{ .Values.bootstrap.nodeInit.chmodKVM | quote }}
            - name: LOAD_KVM_MODULE
              value: {{ .Values.bootstrap.nodeInit.loadKVMModule | quote }}
            - name: WRITE_UDEV_RULE
              value: {{ .Values.bootstrap.nodeInit.writeUdevRule | quote }}
            - name: CREATE_HOST_DIRS
              value: {{ .Values.bootstrap.nodeInit.createHostDirs | quote }}
            - name: CHECK_MASTER_CONNECTIVITY
              value: {{ .Values.bootstrap.nodeInit.checkMasterConnectivity | quote }}
            - name: CUBE_MASTER_ENDPOINT
              value: {{ include "cube.masterEndpoint" . | quote }}
            - name: LOOPBACK_ENABLED
              value: {{ .Values.bootstrap.nodeInit.dataCubelet.loopback.enabled | quote }}
            - name: LOOPBACK_IMAGE_PATH
              value: {{ .Values.bootstrap.nodeInit.dataCubelet.loopback.imagePath | quote }}
            - name: LOOPBACK_SIZE
              value: {{ .Values.bootstrap.nodeInit.dataCubelet.loopback.size | quote }}
            - name: CHECK_MEMORY
              value: {{ .Values.bootstrap.nodeInit.checkMemory | quote }}
            - name: MIN_MEMORY_KB
              value: {{ .Values.bootstrap.nodeInit.minMemoryKB | quote }}
            - name: CHECK_CGROUP_CPU
              value: {{ .Values.bootstrap.nodeInit.checkCgroupCPU | quote }}
            - name: CHECK_BPF_FS
              value: {{ .Values.bootstrap.nodeInit.checkBPFFS | quote }}
            - name: CHECK_GLIBC
              value: {{ .Values.bootstrap.nodeInit.checkGlibc | quote }}
            - name: CHECK_CIDR
              value: {{ .Values.bootstrap.nodeInit.checkCIDR | quote }}
            - name: CHECK_HOST_PORTS
              value: {{ .Values.bootstrap.nodeInit.checkHostPorts | quote }}
            - name: CUBE_NODE_HOST_NETWORK
              value: {{ .Values.cubeNode.hostNetwork | quote }}
            - name: HOST_PORT_RESERVED_PORTS
              value: {{ include "cube.hostPortReserved" . | quote }}
            - name: CHECK_CUBECOW_DEPS
              value: {{ .Values.bootstrap.nodeInit.checkCubecowDeps | quote }}
            - name: CUBE_PVM_ENABLE
              value: {{ ternary "1" "0" .Values.cubeNode.pvmGuestKernel.enabled | quote }}
            - name: CUBE_SANDBOX_NETWORK_CIDR
              value: {{ .Values.cubeNode.network.cidr | quote }}
            - name: CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK
              value: {{ ternary "1" "0" .Values.cubeNode.network.cidrSkipConflictCheck | quote }}
            - name: PREP_GENERATION
              value: {{ .Values.cubeNodeBootstrap.prepGeneration | quote }}
            - name: DESIRED_KERNEL_PATTERN
              value: {{ .Values.bootstrap.pvmHostKernel.desiredKernelPattern | quote }}
            - name: KERNEL_BOOT_ARGS
              value: {{ .Values.bootstrap.pvmHostKernel.bootArgs | quote }}
          volumeMounts:
            {{- include "cube.bootstrapHostVolumeMounts" . | nindent 12 }}
            {{- include "cube.bootstrapDataVolumeMounts" . | nindent 12 }}
        {{- end }}
      containers:
        - name: write-node-prep-ready
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.waitNodePrep "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.waitNodePrep.pullPolicy }}
          command: ["/usr/bin/tini", "-s", "--", "/scripts/write-node-prep-ready.sh"]
          securityContext:
            seccompProfile:
              type: RuntimeDefault
            allowPrivilegeEscalation: false
            capabilities:
              drop: ["ALL"]
            readOnlyRootFilesystem: true
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            - name: STATE_DIR
              value: {{ .Values.hostPaths.bootstrapState | quote }}
            - name: PREP_GENERATION
              value: {{ .Values.cubeNodeBootstrap.prepGeneration | quote }}
            - name: PVM_ENABLED
              value: {{ ternary "1" "0" .Values.bootstrap.pvmHostKernel.enabled | quote }}
            - name: NODE_INIT_ENABLED
              value: {{ ternary "1" "0" .Values.bootstrap.nodeInit.enabled | quote }}
            - name: CUBE_NODE_HOST_NETWORK
              value: {{ .Values.cubeNode.hostNetwork | quote }}
            - name: HOST_PORT_RESERVED_PORTS
              value: {{ include "cube.hostPortReserved" . | quote }}
            - name: DESIRED_KERNEL_PATTERN
              value: {{ .Values.bootstrap.pvmHostKernel.desiredKernelPattern | quote }}
            - name: KERNEL_BOOT_ARGS
              value: {{ .Values.bootstrap.pvmHostKernel.bootArgs | quote }}
            {{- if and (not .Values.bootstrap.pvmHostKernel.enabled) (not .Values.bootstrap.nodeInit.enabled) }}
            - name: PREP_MODE
              value: noop
            {{- end }}
          volumeMounts:
            - name: bootstrap-state
              mountPath: {{ .Values.hostPaths.bootstrapState }}
          {{- with .Values.cubeNodeBootstrap.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
      volumes:
        {{- include "cube.bootstrapVolumes" . | nindent 8 }}
{{- end -}}

{{- define "cube.workload.installer" }}
    metadata:
      labels:
        {{- include "cube.selectorLabels" . | nindent 8 }}
        app.kubernetes.io/component: cube-node-installer
      annotations:
        {{- with .Values.cubeNodeInstaller.podAnnotations }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
    spec:
      serviceAccountName: {{ include "cube.nodeServiceAccountName" . }}
      automountServiceAccountToken: true
      # Installer only stages files; no host PID / dataplane netns needed.
      hostPID: false
      dnsPolicy: ClusterFirst
      terminationGracePeriodSeconds: {{ .Values.cubeNodeInstaller.terminationGracePeriodSeconds }}
      priorityClassName: {{ include "cube.computePriorityClassName" . }}
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- include "cube.computePlacement" . | nindent 6 }}
      containers:
        - name: cube-shim-install
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeShim "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeShim.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.installerComponentEnv" . | nindent 12 }}
            - name: CUBE_COMPONENT
              value: cube-shim
            - name: CUBE_ROLE
              value: install
          volumeMounts:
            {{- include "cube.installerVolumeMounts" . | nindent 12 }}
          {{- with .Values.cubeNodeInstaller.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        - name: cube-kernel-install
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeKernel "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeKernel.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.installerComponentEnv" . | nindent 12 }}
            - name: CUBE_COMPONENT
              value: cube-kernel
            - name: CUBE_ROLE
              value: install
          volumeMounts:
            {{- include "cube.installerVolumeMounts" . | nindent 12 }}
          {{- with .Values.cubeNodeInstaller.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}

        - name: cube-guest-install
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeGuest "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeGuest.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.installerComponentEnv" . | nindent 12 }}
            - name: CUBE_COMPONENT
              value: cube-guest
            - name: CUBE_ROLE
              value: install
          volumeMounts:
            {{- include "cube.installerVolumeMounts" . | nindent 12 }}
          {{- with .Values.cubeNodeInstaller.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        - name: cube-agent-install
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeAgent "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeAgent.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
          env:
            {{- include "cube.installerComponentEnv" . | nindent 12 }}
            - name: CUBE_COMPONENT
              value: cube-agent
            - name: CUBE_ROLE
              value: install
          volumeMounts:
            {{- include "cube.installerVolumeMounts" . | nindent 12 }}
          {{- with .Values.cubeNodeInstaller.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
      volumes:
        - name: toolbox
          hostPath:
            path: {{ .Values.hostPaths.toolbox }}
            type: DirectoryOrCreate
        - name: bootstrap-state
          hostPath:
            path: {{ .Values.hostPaths.bootstrapState }}
            type: DirectoryOrCreate
        - name: data-cubelet
          hostPath:
            path: {{ .Values.hostPaths.dataCubelet }}
            type: DirectoryOrCreate
{{- end -}}

{{- define "cube.workload.juicefs" -}}
{{- $meta := default dict ((.Values.cubeJuiceFS).metadata) }}
    metadata:
      labels:
        {{- include "cube.selectorLabels" . | nindent 8 }}
        app.kubernetes.io/component: cube-juicefs
      annotations:
        cube.tencent.com/juicefs-config-hash: {{ include "cube.juicefsConfigHash" . | quote }}
    spec:
      serviceAccountName: {{ include "cube.nodeServiceAccountName" . }}
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: {{ add (include "cube.shutdownWaitSeconds" .) (.Values.cubeJuiceFS.terminationGracePeriodSeconds | default 30) }}
      priorityClassName: {{ include "cube.computePriorityClassName" . }}
      {{- include "cube.computePlacement" . | nindent 6 }}
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      initContainers:
        - name: wait-node-prep
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.waitNodePrep "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.waitNodePrep.pullPolicy }}
          env:
            - name: STATE_DIR
              value: {{ .Values.hostPaths.bootstrapState | quote }}
          volumeMounts:
            - name: bootstrap-state
              mountPath: {{ .Values.hostPaths.bootstrapState }}
          {{- with .Values.cubeNodeBootstrap.waitResources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        - name: wait-volume-format
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.juicefs "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.juicefs.pullPolicy }}
          command: ["/bin/sh", "-ec"]
          args:
            - |
              i=0
              until juicefs status "$JFS_META_URL" >/dev/null 2>&1; do
                i=$((i + 1))
                [ "$i" -lt 180 ] || { echo "timed out waiting for JuiceFS format" >&2; exit 1; }
                sleep 5
              done
          env:
            - name: JFS_META_URL
              value: {{ include "cube.juicefsMetadataURL" . | quote }}
            - name: META_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "cube.juicefsMetadataSecretName" . }}
                  key: {{ $meta.passwordKey | default "meta-password" }}
      containers:
        - name: juicefs
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.juicefs "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.juicefs.pullPolicy }}
          command: ["/usr/bin/flock", "--no-fork", {{ printf "%s/.juicefs.lock" .Values.hostPaths.dataCubelet | quote }}, "/usr/local/bin/juicefs"]
          securityContext:
            privileged: {{ .Values.security.privileged }}
            capabilities:
              add: ["SYS_ADMIN"]
          args:
            - mount
            - --no-usage-report
            - --cache-dir
            - {{ .Values.cubeJuiceFS.cacheDir | quote }}
            - --cache-size
            - {{ .Values.cubeJuiceFS.cacheSizeMB | quote }}
            {{- range .Values.cubeJuiceFS.mountOptions }}
            - {{ . | quote }}
            {{- end }}
            - {{ include "cube.juicefsMetadataURL" . | quote }}
            - {{ .Values.cubeJuiceFS.mountPath | quote }}
          env:
            {{- include "cube.shutdownEnv" . | nindent 12 }}
            - name: META_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "cube.juicefsMetadataSecretName" . }}
                  key: {{ $meta.passwordKey | default "meta-password" }}
          lifecycle:
            preStop:
              exec:
                command:
                  - /bin/sh
                  - -ec
                  - |
                    {{- include "cube.requestDrain" . | nindent 20 }}
                    juicefs umount {{ .Values.cubeJuiceFS.mountPath | quote }} || true
          startupProbe:
            exec:
              command:
                - /bin/sh
                - -ec
                - test "$(findmnt -rnU -M {{ .Values.cubeJuiceFS.mountPath | quote }} -o FSTYPE 2>/dev/null)" = "fuse.juicefs"
            periodSeconds: {{ .Values.cubeJuiceFS.probes.startup.periodSeconds }}
            failureThreshold: {{ .Values.cubeJuiceFS.probes.startup.failureThreshold }}
          readinessProbe:
            exec:
              command:
                - /bin/sh
                - -ec
                - test "$(findmnt -rnU -M {{ .Values.cubeJuiceFS.mountPath | quote }} -o FSTYPE 2>/dev/null)" = "fuse.juicefs"
            periodSeconds: {{ .Values.cubeJuiceFS.probes.readiness.periodSeconds }}
            failureThreshold: {{ .Values.cubeJuiceFS.probes.readiness.failureThreshold }}
          volumeMounts:
            {{- include "cube.shutdownTokenMount" . | nindent 12 }}
            - name: data-cubelet
              mountPath: {{ .Values.hostPaths.dataCubelet }}
              mountPropagation: Bidirectional
            - name: dev-fuse
              mountPath: /dev/fuse
          {{- with .Values.cubeJuiceFS.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
      volumes:
        {{- include "cube.shutdownTokenVolume" . | nindent 8 }}
        - name: bootstrap-state
          hostPath:
            path: {{ .Values.hostPaths.bootstrapState }}
            type: DirectoryOrCreate
        - name: data-cubelet
          hostPath:
            path: {{ .Values.hostPaths.dataCubelet }}
            type: DirectoryOrCreate
        - name: dev-fuse
          hostPath:
            path: /dev/fuse
            type: CharDevice
{{- end -}}
