{{- define "gvList" -}}
{{- $groupVersions := . -}}

---
title: API Reference
weight: 60
---

## Packages
{{- range $groupVersions }}
- {{ markdownRenderGVLink . }}
{{- end }}

{{ range $groupVersions }}
{{ template "gvDetails" . }}
{{ end }}

{{- end -}}
