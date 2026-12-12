{{- define "cube.shutdownEnv" -}}
- name: CUBE_SHUTDOWN_NODE
  valueFrom:
    fieldRef:
      fieldPath: spec.nodeName
- name: CUBE_SHUTDOWN_URL
  value: {{ printf "http://%s.%s.svc:8080/internal/v1/nodes" (include "cube.nodeOperatorName" .) .Release.Namespace | quote }}
{{- end -}}

{{- define "cube.shutdownTokenMount" -}}
- name: shutdown-token
  mountPath: /var/run/cube-shutdown-token
  readOnly: true
{{- end -}}

{{- define "cube.shutdownTokenVolume" -}}
- name: shutdown-token
  projected:
    sources:
      - serviceAccountToken:
          audience: cube-node-operator
          expirationSeconds: 3600
          path: token
{{- end -}}

{{- define "cube.shutdownWaitSeconds" -}}
{{- $pause := .Values.nodeRollout.upgradeStrategy.pauseResume -}}
{{- $wait := int $pause.drainTimeoutSeconds -}}
{{- if eq ($pause.uploadPolicy | default "local") "upload" -}}
{{- $wait = add $wait (int $pause.uploadTimeoutSeconds) -}}
{{- end -}}
{{- add $wait 10 -}}
{{- end -}}

{{- define "cube.storageShutdownWaitSeconds" -}}
{{- $pause := .Values.nodeRollout.upgradeStrategy.pauseResume -}}
{{- add (add (int $pause.drainTimeoutSeconds) (int $pause.uploadTimeoutSeconds)) 10 -}}
{{- end -}}

{{- define "cube.requestDrain" -}}
timeout {{ add .Values.nodeRollout.upgradeStrategy.pauseResume.drainTimeoutSeconds 5 }} \
  curl --fail --silent --show-error --connect-timeout 3 \
  --retry 2 --retry-connrefused --retry-max-time 5 --request POST \
  --header @- "${CUBE_SHUTDOWN_URL}/${CUBE_SHUTDOWN_NODE}/pre-stop" <<EOF || true
Authorization: Bearer $(cat /var/run/cube-shutdown-token/token)
EOF
{{- end -}}

{{- define "cube.requestStorageDrain" -}}
{{- $pause := .Values.nodeRollout.upgradeStrategy.pauseResume -}}
timeout {{ add (add (int $pause.drainTimeoutSeconds) (int $pause.uploadTimeoutSeconds)) 5 }} \
  curl --fail --silent --show-error --connect-timeout 3 \
  --retry 2 --retry-connrefused --retry-max-time 5 --request POST \
  --header @- "${CUBE_SHUTDOWN_URL}/${CUBE_SHUTDOWN_NODE}/pre-stop" <<EOF || true
Authorization: Bearer $(cat /var/run/cube-shutdown-token/token)
EOF
{{- end -}}

{{- define "cube.shutdownWait" -}}
lifecycle:
  preStop:
    exec:
      command:
        - /bin/sh
        - -c
        - timeout {{ include "cube.shutdownWaitSeconds" . }} sh -c 'until test -f /run/cube-shutdown/drained || flock -n /run/cube-shutdown/cubelet.lock true; do sleep 1; done' || true
{{- end -}}

{{- define "cube.shutdownMarkerMount" -}}
- name: shutdown-marker
  mountPath: /run/cube-shutdown
{{- end -}}
