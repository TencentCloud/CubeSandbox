{{- define "cube.nodeRollout" -}}
{{- $path := "cubeNode.statefulSet.rollout" -}}
{{- $input := .Values.cubeNode.statefulSet.rollout -}}
{{- if and (ne (kindOf $input) "invalid") (not (kindIs "map" $input)) -}}
  {{- fail (printf "%s must be a map" $path) -}}
{{- end -}}
{{- $input = $input | default dict -}}
{{- $enabled := true -}}
{{- if hasKey $input "enabled" -}}
  {{- $enabled = $input.enabled -}}
  {{- if not (kindIs "bool" $enabled) -}}
    {{- fail (printf "%s.enabled must be a boolean" $path) -}}
  {{- end -}}
{{- end -}}
{{- $result := dict "enabled" $enabled -}}
{{- range $field := list "nodes" "excludeNodes" -}}
  {{- $refs := get $input $field -}}
  {{- $clean := list -}}
  {{- if and (hasKey $input $field) (ne (kindOf $refs) "invalid") -}}
    {{- if not (kindIs "slice" $refs) -}}
      {{- fail (printf "%s.%s must be a list of non-empty strings" $path $field) -}}
    {{- end -}}
    {{- if not (and (eq (len $refs) 1) (deepEqual (first $refs) "")) -}}
      {{- range $ref := $refs -}}
        {{- if or (not (kindIs "string" $ref)) (eq (trim $ref) "") -}}
          {{- fail (printf "%s.%s must be a list of non-empty strings" $path $field) -}}
        {{- end -}}
        {{- $clean = append $clean (trim $ref) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
  {{- $_ := set $result $field $clean -}}
{{- end -}}
{{- $selector := $input.nodeSelector -}}
{{- if and (ne (kindOf $selector) "invalid") (not (kindIs "map" $selector)) -}}
  {{- fail (printf "%s.nodeSelector must be a map of strings" $path) -}}
{{- end -}}
{{- $selector = $selector | default dict -}}
{{- range $key, $value := $selector -}}
  {{- if or (eq (trim $key) "") (not (kindIs "string" $value)) -}}
    {{- fail (printf "%s.nodeSelector must map non-empty label keys to strings" $path) -}}
  {{- end -}}
{{- end -}}
{{- $_ := set $result "nodeSelector" $selector -}}
{{- if and (not $enabled) (or $result.nodes $selector $result.excludeNodes) -}}
  {{- fail (printf "%s.enabled=false cannot be combined with nodes, nodeSelector, or excludeNodes" $path) -}}
{{- end -}}
{{- range $ref := $result.nodes -}}
  {{- if has $ref $result.excludeNodes -}}
    {{- fail (printf "%s.nodes and excludeNodes overlap at %q" $path $ref) -}}
  {{- end -}}
{{- end -}}
{{- $result | toJson -}}
{{- end -}}
