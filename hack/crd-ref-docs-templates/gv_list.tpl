{{- define "gvList" -}}
{{- $groupVersions := . -}}

---
title: API Reference
weight: 6
---

## Packages
{{- range $groupVersions }}
- {{ markdownRenderGVLink . }}
{{- end }}

{{ range $groupVersions }}
{{ template "gvDetails" . }}
{{ end }}

{{- end -}}
