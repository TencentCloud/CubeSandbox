{{- define "cube.nodePodTemplate" -}}
{{- $annotations := .Values.cubeNode.podAnnotations | default dict | deepCopy -}}
{{- $resources := .Values.cubeNode.resources | deepCopy -}}
{{- $hostNetwork := .Values.cubeNode.hostNetwork -}}
{{- if and (eq .Values.global.platform "tke") (not $hostNetwork) -}}
{{- $_ := set $annotations "tke.cloud.tencent.com/vpc-ip-claim-delete-policy" "Never" -}}
{{- $eniIP := dict "tke.cloud.tencent.com/eni-ip" "1" -}}
{{- $resources = mergeOverwrite $resources (dict "requests" $eniIP "limits" $eniIP) -}}
{{- end }}
    metadata:
      labels:
        {{- include "cube.selectorLabels" . | nindent 8 }}
        app.kubernetes.io/component: cube-node
      annotations:
        {{- with $annotations }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
    spec:
      serviceAccountName: {{ include "cube.nodeServiceAccountName" . }}
      automountServiceAccountToken: true
      hostPID: {{ .Values.security.hostPID }}
      hostNetwork: {{ $hostNetwork }}
      terminationGracePeriodSeconds: {{ include "cube.nodeTerminationGracePeriodSeconds" . }}
      priorityClassName: {{ include "cube.computePriorityClassName" . }}
      dnsPolicy: {{ ternary "ClusterFirstWithHostNet" "ClusterFirst" $hostNetwork }}
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- include "cube.computePlacement" . | nindent 6 }}
      initContainers:
        # Start CubeNode only after node preparation is ready.
        - name: wait-node-prep
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.waitNodePrep "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.waitNodePrep.pullPolicy }}
          env:
            - name: STATE_DIR
              value: {{ .Values.hostPaths.bootstrapState | quote }}
            - name: CUBELET_SHARED_MNT_PATHS
              value: {{ include "cube.sharedMntPaths" . | quote }}
            {{- if $hostNetwork }}
            - name: CUBE_NODE_HOST_NETWORK
              value: "true"
            {{- end }}
            {{- include "cube.alwaysHostPortEnv" . | nindent 12 }}
          volumeMounts:
            - name: bootstrap-state
              mountPath: {{ .Values.hostPaths.bootstrapState }}
          {{- with .Values.cubeNodeBootstrap.waitResources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        {{- if not $hostNetwork }}
        - name: cube-net-init
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubelet "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubelet.pullPolicy }}
          command: ["/usr/local/bin/cube-net-init"]
          securityContext:
            privileged: true
        {{- end }}
      containers:
        # cube-node-installer installs runtime artifacts.
        - name: cubelet
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubelet "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubelet.pullPolicy }}
          securityContext:
            {{- include "cube.nodeDataplaneSecurityContext" . | nindent 12 }}
          env:
            {{- include "cube.shutdownEnv" . | nindent 12 }}
            {{- include "cube.nodeComponentCommonEnv" . | nindent 12 }}
            - name: CUBE_COMPONENT
              value: cubelet
            - name: CUBE_ROLE
              value: run
            - name: CUBELET_DEPLOYED_IN_BIG_POD
              value: "true"
            - name: CUBELET_SHARED_MNT_PATHS
              value: {{ include "cube.sharedMntPaths" . | quote }}
            {{- if eq (include "cube.volumeS3Enabled" .) "true" }}
            - name: CUBE_S3_PASSWD_DIR
              value: {{ printf "%s/state/volume-s3/passwd" .Values.hostPaths.dataCubelet | quote }}
            - name: CUBE_S3_LOCK_DIR
              value: {{ printf "%s/run/volume-s3" .Values.hostPaths.dataCubelet | quote }}
            {{- end }}
            {{- if .Values.volumeCos.enabled }}
            - name: CUBE_COS_PASSWD_FILE
              value: {{ printf "%s/state/volume-cos/.passwd-cosfs" .Values.hostPaths.dataCubelet | quote }}
            - name: CUBE_COS_LOCK_DIR
              value: {{ printf "%s/run/volume-cos" .Values.hostPaths.dataCubelet | quote }}
            {{- end }}
            {{- with .Values.cubeNode.env }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
            {{- if .Values.cubeS3lvol.enabled }}
            - name: CUBE_S3LVOL_SOCKET
              value: {{ include "cube.s3lvolSocketPath" . | quote }}
            {{- end }}
            {{- if .Values.cubeJuiceFS.enabled }}
            - name: CUBE_JFS_ENABLED
              value: "1"
            - name: CUBE_JFS_MOUNT_PATH
              value: {{ .Values.cubeJuiceFS.mountPath | quote }}
            - name: CUBE_JFS_ROOT
              value: {{ .Values.cubeJuiceFS.root | quote }}
            - name: CUBE_JFS_CACHE_DIR
              value: {{ .Values.cubeJuiceFS.cacheDir | quote }}
            {{- end }}
            {{- if (eq (include "cube.cubestorEnabled" .) "true") }}
            - name: CUBE_CUBESTOR_ENABLED
              value: "1"
            - name: CUBE_CUBESTOR_CONFIG_PATH
              value: "/etc/cubestor/cubestor.conf"
            - name: CUBE_CUBESTOR_FRONTEND_ENDPOINT
              value: {{ printf "%s://127.0.0.1:%s" (((.Values.cubeCubestor.frontend).type) | default "nvme") (include "cube.cubestorFrontendPort" .) | quote }}
            - name: CUBE_CUBESTOR_CONTROL_SOCKET
              value: {{ include "cube.cubestorControlSocket" . | quote }}
            - name: CUBE_CUBESTOR_LOCAL_DIR
              value: {{ include "cube.cubestorLocalDir" . | quote }}
            - name: CUBE_CUBESTOR_SHARE_DIR
              value: {{ include "cube.cubestorShareDir" . | quote }}
            - name: CUBE_CUBESTOR_CLI_HOST_NETNS
              value: {{ ternary "0" "1" $hostNetwork | quote }}
            - name: CUBE_CUBESTOR_COMMAND_TIMEOUT_MS
              value: {{ ((.Values.cubeCubestor.daemon).commandTimeoutMs) | default 30000 | quote }}
            - name: CUBE_CUBESTOR_SYNC_TIMEOUT_MS
              value: {{ ((.Values.cubeCubestor.daemon).syncTimeoutMs) | default 300000 | quote }}
            - name: CUBE_CUBESTOR_VERIFY_CRC
              value: {{ ternary "true" "false" (((.Values.cubeCubestor.daemon).verifyCrc) | default false) | quote }}
            {{- end }}
          ports:
            - name: cubelet-grpc
              containerPort: 9999
            - name: cubelet-http
              containerPort: 9998
            - name: cubelet-debug
              containerPort: 9966
          {{- if .Values.cubeNode.probes.startup.enabled }}
          startupProbe:
            {{- if .Values.cubeNode.probes.startup.exec }}
            exec:
              {{- toYaml .Values.cubeNode.probes.startup.exec | nindent 14 }}
            {{- else }}
            tcpSocket:
              port: {{ .Values.cubeNode.probes.startup.tcpSocketPort }}
            {{- end }}
            periodSeconds: {{ .Values.cubeNode.probes.startup.periodSeconds }}
            failureThreshold: {{ .Values.cubeNode.probes.startup.failureThreshold }}
          {{- end }}
          {{- if .Values.cubeNode.probes.readiness.enabled }}
          readinessProbe:
            {{- if .Values.cubeNode.probes.readiness.exec }}
            exec:
              command:
                {{- toYaml .Values.cubeNode.probes.readiness.exec | nindent 16 }}
            {{- else }}
            tcpSocket:
              port: {{ .Values.cubeNode.probes.readiness.tcpSocketPort }}
            {{- end }}
            initialDelaySeconds: {{ .Values.cubeNode.probes.readiness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeNode.probes.readiness.periodSeconds }}
            failureThreshold: {{ .Values.cubeNode.probes.readiness.failureThreshold }}
          {{- end }}
          {{- if .Values.cubeNode.probes.liveness.enabled }}
          livenessProbe:
            {{- if .Values.cubeNode.probes.liveness.exec }}
            exec:
              command:
                {{- toYaml .Values.cubeNode.probes.liveness.exec | nindent 16 }}
            {{- else }}
            tcpSocket:
              port: {{ .Values.cubeNode.probes.liveness.tcpSocketPort }}
            {{- end }}
            initialDelaySeconds: {{ .Values.cubeNode.probes.liveness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeNode.probes.liveness.periodSeconds }}
            failureThreshold: {{ .Values.cubeNode.probes.liveness.failureThreshold }}
          {{- end }}
          lifecycle:
            preStop:
              exec:
                command:
                  - /bin/sh
                  - -c
                  - |
                    {{- include "cube.requestDrain" . | nindent 20 }}
                    touch /run/cube-shutdown/drained
          volumeMounts:
            {{- include "cube.shutdownTokenMount" . | nindent 12 }}
            {{- include "cube.shutdownMarkerMount" . | nindent 12 }}
            {{- include "cube.nodeDataplaneVolumeMounts" . | nindent 12 }}
          {{- if .Values.volumeCos.enabled }}
            # Cubelet staging preserves plugin config mounts.
            - name: volume-cos-conf
              mountPath: /usr/local/services/cubetoolbox/Cubelet/plugin/volume-cos.conf
              subPath: volume-cos.conf
              readOnly: true
          {{- end }}
          {{- if eq (include "cube.volumeS3Enabled" .) "true" }}
            - name: volume-s3-conf
              mountPath: /usr/local/services/cubetoolbox/Cubelet/plugin/volume-s3.conf
              subPath: volume-s3.conf
              readOnly: true
            {{- if .Values.volumeS3.credentialsExistingSecret }}
            - name: volume-s3-credentials
              mountPath: /etc/cube/s3-credentials
              readOnly: true
            {{- end }}
          {{- end }}
          {{- if .Values.cubeS3lvol.enabled }}
            - name: s3lvol-rpc
              mountPath: /var/run/s3lvol
          {{- end }}
          {{- if (eq (include "cube.cubestorEnabled" .) "true") }}
            - name: cubestor-conf
              mountPath: /etc/cubestor
              readOnly: true
            - name: cubestor-run
              mountPath: /run/cubestor
          {{- end }}
          resources:
            {{- toYaml $resources | nindent 12 }}
        - name: cube-egress
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeEgress "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeEgress.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
            capabilities:
              add:
                - NET_ADMIN
                - NET_RAW
                - NET_BIND_SERVICE
                - CHOWN
                - SETUID
                - SETGID
                - DAC_READ_SEARCH
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            - name: CUBE_EGRESS_BOOTSTRAP_URL
              value: {{ .Values.cubeEgress.bootstrapURL | quote }}
            {{- if hasKey .Values.cubeEgress "injectionMode" }}
            - name: CUBE_EGRESS_INJECTION_MODE
              value: {{ .Values.cubeEgress.injectionMode | quote }}
            {{- end }}
            - name: CUBE_EGRESS_DEBUG_DUMP
              value: {{ ternary "1" "0" .Values.cubeEgress.debugDump | quote }}
            - name: CUBE_EGRESS_ADMIN_PORT
              value: {{ .Values.cubeEgress.adminPort | quote }}
          ports:
            - name: egress-admin
              containerPort: {{ .Values.cubeEgress.adminPort }}
            - name: egress-http
              containerPort: 8080
            - name: egress-https
              containerPort: 8443
          {{- if .Values.cubeEgress.probes.readiness.enabled }}
          readinessProbe:
            exec:
              command:
                - /bin/bash
                - -ec
                - {{ printf "curl -fsS http://127.0.0.1:%v%s >/dev/null" .Values.cubeEgress.probes.readiness.port .Values.cubeEgress.probes.readiness.path | quote }}
            initialDelaySeconds: {{ .Values.cubeEgress.probes.readiness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeEgress.probes.readiness.periodSeconds }}
            failureThreshold: {{ .Values.cubeEgress.probes.readiness.failureThreshold }}
          {{- end }}
          {{- if .Values.cubeEgress.probes.liveness.enabled }}
          livenessProbe:
            exec:
              command:
                - /bin/bash
                - -ec
                - {{ printf "curl -fsS http://127.0.0.1:%v%s >/dev/null" .Values.cubeEgress.probes.liveness.port .Values.cubeEgress.probes.liveness.path | quote }}
            initialDelaySeconds: {{ .Values.cubeEgress.probes.liveness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeEgress.probes.liveness.periodSeconds }}
            failureThreshold: {{ .Values.cubeEgress.probes.liveness.failureThreshold }}
          {{- end }}
          {{- include "cube.shutdownWait" . | nindent 10 }}
          volumeMounts:
            {{- include "cube.shutdownMarkerMount" . | nindent 12 }}
            - name: cube-egress-ca
              mountPath: /etc/cube/ca
              readOnly: true
            - name: data-log
              mountPath: {{ .Values.hostPaths.dataLog }}
            - name: cube-egress-run
              mountPath: /var/run/openresty
            - name: toolbox
              mountPath: /usr/local/services/cubetoolbox
          {{- with .Values.cubeEgress.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        - name: cube-egress-net
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeEgressNet "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeEgressNet.pullPolicy }}
          securityContext:
            privileged: {{ .Values.security.privileged }}
            capabilities:
              add:
                - NET_ADMIN
                - NET_RAW
                - SYS_MODULE
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            - name: CUBE_INGRESS_IFACE
              value: {{ .Values.cubeEgress.network.ingressInterface | quote }}
            - name: CUBE_TPROXY_ON_IP
              value: {{ .Values.cubeEgress.network.tproxyOnIP | quote }}
            - name: CUBE_EGRESS_NET_INITIAL_WAIT_SECONDS
              value: {{ .Values.cubeEgress.network.initialWaitSeconds | quote }}
            - name: CUBE_EGRESS_NET_SKIP_TEARDOWN
              value: {{ not $hostNetwork | quote }}
            - name: CUBE_EGRESS_NET_REAPPLY_INTERVAL_SECONDS
              value: {{ .Values.cubeEgress.network.reapplyIntervalSeconds | quote }}
          {{- if .Values.cubeEgress.network.probes.readiness.enabled }}
          readinessProbe:
            exec:
              command:
                - /bin/bash
                - -ec
                - {{ include "cube.egressNetProbeCommand" . | replace "\r" "" | quote }}
            initialDelaySeconds: {{ .Values.cubeEgress.network.probes.readiness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeEgress.network.probes.readiness.periodSeconds }}
            failureThreshold: {{ .Values.cubeEgress.network.probes.readiness.failureThreshold }}
          {{- end }}
          {{- if .Values.cubeEgress.network.probes.liveness.enabled }}
          livenessProbe:
            exec:
              command:
                - /bin/bash
                - -ec
                - {{ include "cube.egressNetProbeCommand" . | replace "\r" "" | quote }}
            initialDelaySeconds: {{ .Values.cubeEgress.network.probes.liveness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeEgress.network.probes.liveness.periodSeconds }}
            failureThreshold: {{ .Values.cubeEgress.network.probes.liveness.failureThreshold }}
          {{- end }}
          {{- include "cube.shutdownWait" . | nindent 10 }}
          volumeMounts:
            {{- include "cube.shutdownMarkerMount" . | nindent 12 }}
            - name: lib-modules
              mountPath: /lib/modules
              readOnly: true
            - name: toolbox
              mountPath: /usr/local/services/cubetoolbox
          {{- with .Values.cubeEgress.netResources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        {{- if .Values.cubeS3lvol.enabled }}
        - name: cube-s3lvol
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.cubeS3lvol "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.cubeS3lvol.pullPolicy }}
          command: ["/usr/bin/flock", "--no-fork", {{ printf "%s/.s3lvol.lock" .Values.hostPaths.dataCubelet | quote }}, "/usr/bin/tini", "-s", "--", "/usr/local/bin/cube-s3lvol-entrypoint.sh"]
          {{- include "cube.shutdownWait" . | nindent 10 }}
          securityContext:
            {{- include "cube.nodeDataplaneSecurityContext" . | nindent 12 }}
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: S3LVOL_ROOT
              value: /opt/s3lvol
            - name: RCOW_RPC_SOCK
              value: {{ include "cube.s3lvolSocketPath" . | quote }}
            - name: RCOW_S3_CFG
              value: /etc/s3lvol/s3.cfg
            - name: RCOW_WAL_IMG
              value: /data/cubelet/rcow/wal_bdev.img
            - name: RCOW_RUN_DIR
              value: /var/run/s3lvol
            - name: RCOW_LOG_DIR
              value: /data/log/rcow
            - name: RCOW_LISTEN_ADDR
              value: {{ .Values.cubeS3lvol.listenAddr | quote }}
            - name: RCOW_LISTEN_PORT
              value: {{ .Values.cubeS3lvol.listenPort | quote }}
            - name: RCOW_TGT_MEM_MB
              value: {{ .Values.cubeS3lvol.tgtMemMB | quote }}
            - name: RCOW_CACHE_HOT_BUFS
              value: {{ .Values.cubeS3lvol.cacheHotBufs | quote }}
            - name: RCOW_JOURNAL_MB
              value: {{ .Values.cubeS3lvol.journalMB | quote }}
            - name: RCOW_WAL_MB
              value: {{ .Values.cubeS3lvol.walMB | quote }}
            - name: RCOW_CACHE_MB
              value: {{ .Values.cubeS3lvol.cacheMB | quote }}
            {{- if .Values.cubeS3lvol.lvsName }}
            - name: RCOW_LVS_NAME
              value: {{ .Values.cubeS3lvol.lvsName | quote }}
            {{- end }}
            {{- if .Values.cubeS3lvol.cpuMask }}
            - name: RCOW_TGT_CPUMASK
              value: {{ .Values.cubeS3lvol.cpuMask | quote }}
            {{- end }}
          {{- if .Values.cubeS3lvol.probes.startup.enabled }}
          startupProbe:
            exec:
              command:
                - /bin/bash
                - -ec
                - {{ include "cube.s3lvolProbeCommand" . | replace "\r" "" | quote }}
            timeoutSeconds: {{ .Values.cubeS3lvol.probes.startup.timeoutSeconds }}
            periodSeconds: {{ .Values.cubeS3lvol.probes.startup.periodSeconds }}
            failureThreshold: {{ .Values.cubeS3lvol.probes.startup.failureThreshold }}
          {{- end }}
          {{- if .Values.cubeS3lvol.probes.readiness.enabled }}
          readinessProbe:
            exec:
              command:
                - /bin/bash
                - -ec
                - {{ include "cube.s3lvolProbeCommand" . | replace "\r" "" | quote }}
            timeoutSeconds: {{ .Values.cubeS3lvol.probes.readiness.timeoutSeconds }}
            initialDelaySeconds: {{ .Values.cubeS3lvol.probes.readiness.initialDelaySeconds }}
            periodSeconds: {{ .Values.cubeS3lvol.probes.readiness.periodSeconds }}
            failureThreshold: {{ .Values.cubeS3lvol.probes.readiness.failureThreshold }}
          {{- end }}
          volumeMounts:
            {{- include "cube.shutdownMarkerMount" . | nindent 12 }}
            - name: data-cubelet
              mountPath: {{ .Values.hostPaths.dataCubelet }}
            - name: data-log
              mountPath: {{ .Values.hostPaths.dataLog }}
            - name: dev
              mountPath: /dev
            - name: sys
              mountPath: /sys
            - name: lib-modules
              mountPath: /lib/modules
              readOnly: true
            - name: s3lvol-rpc
              mountPath: /var/run/s3lvol
            - name: s3lvol-shm
              mountPath: /dev/shm
            - name: s3lvol-cfg
              mountPath: /etc/s3lvol
              readOnly: true
          {{- with .Values.cubeS3lvol.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
        {{- end }}
      {{- if eq (include "cube.opsAgentEnabled" .) "true" }}
{{ include "cube.opsAgentContainer" . }}
      {{- end }}
      volumes:
        {{- include "cube.shutdownTokenVolume" . | nindent 8 }}
        - name: shutdown-marker
          emptyDir: {}
        - name: host-root
          hostPath:
            path: {{ .Values.hostPaths.root }}
            type: Directory
        - name: toolbox
          hostPath:
            path: {{ .Values.hostPaths.toolbox }}
            type: DirectoryOrCreate
        - name: bootstrap-state
          hostPath:
            path: {{ .Values.hostPaths.bootstrapState }}
            type: DirectoryOrCreate
        - name: cube-pid
          emptyDir:
            medium: Memory
            sizeLimit: 8Mi
        - name: dev
          hostPath:
            path: {{ .Values.hostPaths.dev }}
            type: Directory
        - name: dev-shm
          hostPath:
            path: {{ .Values.hostPaths.devShm }}
            type: Directory
        - name: sys
          hostPath:
            path: {{ .Values.hostPaths.sys }}
            type: Directory
        - name: lib-modules
          hostPath:
            path: {{ .Values.hostPaths.libModules }}
            type: Directory
        - name: data-cubelet
          hostPath:
            path: {{ .Values.hostPaths.dataCubelet }}
            type: DirectoryOrCreate
        - name: data-log
          hostPath:
            path: {{ .Values.hostPaths.dataLog }}
            type: DirectoryOrCreate
        - name: data-cube-shim
          hostPath:
            path: {{ .Values.hostPaths.dataCubeShim }}
            type: DirectoryOrCreate
        - name: data-snapshot-pack
          hostPath:
            path: {{ .Values.hostPaths.dataSnapshotPack }}
            type: DirectoryOrCreate
        - name: data-cube-shared
          hostPath:
            path: {{ .Values.hostPaths.dataCubeShared }}
            type: DirectoryOrCreate
        - name: data-shared
          hostPath:
            path: {{ .Values.hostPaths.dataShared }}
            type: DirectoryOrCreate
        - name: tmp-cube
          hostPath:
            path: {{ .Values.hostPaths.tmpCube }}
            type: DirectoryOrCreate
        - name: run-containerd
          hostPath:
            path: {{ .Values.hostPaths.runContainerd }}
            type: DirectoryOrCreate
        - name: run-vc
          hostPath:
            path: {{ .Values.hostPaths.runVc }}
            type: DirectoryOrCreate
      {{- if .Values.volumeCos.enabled }}
        - name: volume-cos-conf
          secret:
            secretName: {{ include "cube.volumeCosSecretName" . }}
            defaultMode: 0400
      {{- end }}
      {{- if eq (include "cube.volumeS3Enabled" .) "true" }}
        - name: volume-s3-conf
          secret:
            secretName: {{ include "cube.volumeS3SecretName" . }}
            defaultMode: 0400
        {{- if .Values.volumeS3.credentialsExistingSecret }}
        - name: volume-s3-credentials
          secret:
            secretName: {{ .Values.volumeS3.credentialsExistingSecret | quote }}
            defaultMode: 0400
        {{- end }}
      {{- end }}
        - name: cube-egress-ca
          secret:
            secretName: {{ include "cube.egressCASecretName" . }}
        - name: cube-egress-run
          emptyDir:
            medium: Memory
            sizeLimit: 64Mi
      {{- if .Values.cubeS3lvol.enabled }}
        - name: s3lvol-rpc
          emptyDir:
            medium: Memory
            sizeLimit: 1Mi
        - name: s3lvol-shm
          hostPath:
            path: /dev/shm/cube-s3lvol
            type: DirectoryOrCreate
        - name: s3lvol-cfg
          secret:
            secretName: {{ include "cube.s3lvolSecretName" . }}
            defaultMode: 0400
      {{- end }}
      {{- if (eq (include "cube.cubestorEnabled" .) "true") }}
        - name: cubestor-conf
          configMap:
            name: {{ include "cube.cubestorConfigMapName" . }}
            defaultMode: 0444
        - name: cubestor-run
          hostPath:
            path: {{ trimSuffix "/" (.Values.cubeCubestor.runDir | default "/run/cubestor") }}
            type: DirectoryOrCreate
      {{- end }}
{{- end }}
