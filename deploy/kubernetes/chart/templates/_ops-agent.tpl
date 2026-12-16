{{- define "cube.opsAgentContainer" }}
        - name: ops-agent
          image: {{ include "cube.cubeImage" (dict "image" .Values.images.opsAgent "context" $) | quote }}
          imagePullPolicy: {{ .Values.images.opsAgent.pullPolicy }}
          args:
            - --config
            - /etc/ops-agent/config.yaml
          env:
            {{- include "cube.timezoneEnv" . | nindent 12 }}
            # Identity matches the cubelet registration (nodeIDSource default).
            - name: OPS_AGENT_NODE_ID
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: OPS_AGENT_LISTEN_ADDR
              value: {{ printf "0.0.0.0:%v" .Values.opsAgent.port | quote }}
            - name: OPS_AGENT_CUBEOPS_URL
              value: {{ include "cube.opsEndpointHTTP" . | quote }}
            - name: OPS_AGENT_DYNAMICCONF_PATH
              value: /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml
            {{- include "cube.internalAuthModeEnv" . | nindent 12 }}
            {{- include "cube.internalAuthTokenFileEnv" (dict "env" "CUBE_NODE_TOKEN" "key" "cube-node-token") | nindent 12 }}
            {{- with .Values.opsAgent.extraEnv }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
          ports:
            - name: http
              containerPort: {{ .Values.opsAgent.port }}
              protocol: TCP
          volumeMounts:
            {{- include "cube.internalAuthVolumeMounts" . | nindent 12 }}
            - name: toolbox
              mountPath: /usr/local/services/cubetoolbox
            - name: data-log
              mountPath: {{ .Values.hostPaths.dataLog }}
          livenessProbe:
            httpGet:
              path: /health
              port: {{ .Values.opsAgent.port }}
            initialDelaySeconds: 5
            periodSeconds: 30
          {{- with .Values.opsAgent.resources }}
          resources:
            {{- toYaml . | nindent 12 }}
          {{- end }}
{{- end }}
