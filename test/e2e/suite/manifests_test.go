// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"text/template"
)

// Server is a ktwl server workload and its Service.
type Server struct {
	NS, Name       string
	Kind           string // Deployment (default), StatefulSet or DaemonSet
	Replicas       int
	Args           []string // ktwl serve flags
	Limit, Request string   // CPU; empty: none
	Guaranteed     bool     // request = limit for CPU and memory
	TLS            bool     // also port 8443, named https
	RestartResize  bool     // CPU resizePolicy RestartContainer
	PodLimit       string   // pod-level CPU limit
	Sidecar        string   // CPU limit of a native sidecar (empty: none)
	Second         string   // CPU limit of a second app container on port 9090 (empty: none)
	Node           string   // pin to this node
	Sysctls        bool     // net.ipv4.tcp_fastopen=3
	Env            map[string]string
	NoReadiness    bool
}

// Load is a ktwl load generator.
type Load struct {
	NS, Name string
	Args     []string // ktwl load flags
	Node     string
	Sysctls  bool
}

var serverTpl = template.Must(template.New("s").Funcs(template.FuncMap{"join": strings.Join}).Parse(`
{{- $kind := or .S.Kind "Deployment" -}}
apiVersion: apps/v1
kind: {{$kind}}
metadata: {name: {{.S.Name}}, namespace: {{.S.NS}}}
spec:
  {{- if ne $kind "DaemonSet"}}
  replicas: {{.S.Replicas}}
  {{- end}}
  {{- if eq $kind "StatefulSet"}}
  serviceName: {{.S.Name}}
  podManagementPolicy: Parallel
  {{- end}}
  selector: {matchLabels: {app: {{.S.Name}}}}
  template:
    metadata: {labels: {app: {{.S.Name}}}}
    spec:
      terminationGracePeriodSeconds: 1
      {{- if .S.Node}}
      nodeSelector: {kubernetes.io/hostname: {{.S.Node}}}
      {{- else if ne $kind "DaemonSet"}}
      topologySpreadConstraints:
        - {maxSkew: 1, topologyKey: kubernetes.io/hostname, whenUnsatisfiable: ScheduleAnyway, labelSelector: {matchLabels: {app: {{.S.Name}}}}}
      {{- end}}
      {{- if eq $kind "DaemonSet"}}
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms: [{matchExpressions: [{key: node-role.kubernetes.io/control-plane, operator: DoesNotExist}]}]
      {{- end}}
      {{- if .S.Sysctls}}
      securityContext: {sysctls: [{name: net.ipv4.tcp_fastopen, value: "3"}]}
      {{- end}}
      {{- if .S.PodLimit}}
      resources: {limits: {cpu: "{{.S.PodLimit}}", memory: 256Mi}, requests: {cpu: 100m, memory: 64Mi}}
      {{- end}}
      {{- if .S.Sidecar}}
      initContainers:
        - name: sidecar
          image: {{.Image}}
          restartPolicy: Always
          command: ["/ktwl", "serve", "-ports", "9191", "-cpu", "0"]
          resources: {limits: {cpu: "{{.S.Sidecar}}", memory: 64Mi}, requests: {cpu: 10m, memory: 32Mi}}
      {{- end}}
      containers:
        - name: app
          image: {{.Image}}
          command: ["/ktwl", "serve"{{range .S.Args}}, "{{.}}"{{end}}]
          {{- if .S.Env}}
          env:
          {{- range $k, $v := .S.Env}}
            - {name: {{$k}}, value: "{{$v}}"}
          {{- end}}
          {{- end}}
          ports:
            - {name: http, containerPort: 8080}
            {{- if .S.TLS}}
            - {name: https, containerPort: 8443}
            {{- end}}
          {{- if not .S.NoReadiness}}
          readinessProbe: {httpGet: {path: /healthz, port: 8080}, periodSeconds: 1}
          {{- end}}
          {{- if .S.RestartResize}}
          resizePolicy: [{resourceName: cpu, restartPolicy: RestartContainer}]
          {{- end}}
          {{- if not .S.PodLimit}}
          resources:
            {{- if .S.Guaranteed}}
            requests: {cpu: "{{.S.Limit}}", memory: 64Mi}
            limits: {cpu: "{{.S.Limit}}", memory: 64Mi}
            {{- else}}
            requests: {cpu: "{{or .S.Request "50m"}}", memory: 32Mi}
            limits: { {{- if .S.Limit}}cpu: "{{.S.Limit}}", {{end}}memory: 128Mi}
            {{- end}}
          {{- end}}
        {{- if .S.Second}}
        - name: second
          image: {{.Image}}
          command: ["/ktwl", "serve", "-ports", "9090", "-cpu", "1ms"]
          ports: [{name: alt, containerPort: 9090}]
          resources: {limits: {cpu: "{{.S.Second}}", memory: 64Mi}, requests: {cpu: 10m, memory: 32Mi}}
        {{- end}}
---
apiVersion: v1
kind: Service
metadata: {name: {{.S.Name}}, namespace: {{.S.NS}}}
spec:
  {{- if eq $kind "StatefulSet"}}
  {{- end}}
  selector: {app: {{.S.Name}}}
  ports:
    - {name: http, port: 80, targetPort: 8080}
    {{- if .S.TLS}}
    - {name: https, port: 443, targetPort: 8443}
    {{- end}}
    {{- if .S.Second}}
    - {name: alt, port: 9090, targetPort: 9090}
    {{- end}}
`))

var loadTpl = template.Must(template.New("l").Parse(`
apiVersion: apps/v1
kind: Deployment
metadata: {name: {{.L.Name}}, namespace: {{.L.NS}}}
spec:
  replicas: 1
  selector: {matchLabels: {app: {{.L.Name}}}}
  template:
    metadata: {labels: {app: {{.L.Name}}}}
    spec:
      terminationGracePeriodSeconds: 1
      {{- if .L.Node}}
      nodeSelector: {kubernetes.io/hostname: {{.L.Node}}}
      {{- end}}
      {{- if .L.Sysctls}}
      securityContext: {sysctls: [{name: net.ipv4.tcp_fastopen, value: "3"}]}
      {{- end}}
      containers:
        - name: load
          image: {{.Image}}
          command: ["/ktwl", "load"{{range .L.Args}}, "{{.}}"{{end}}]
          resources: {requests: {cpu: 50m, memory: 32Mi}}
          {{- if not .Always}}
          # Started once the control server listens: with -dial-early that is
          # after every connection is open, which a slow node can delay. Exec,
          # since it listens on 127.0.0.1 only; a startup probe, so the exec
          # stops after the first success instead of running every second
          # during the counting window.
          startupProbe: {exec: {command: ["/ktwl", "ctl", "ping"]}, periodSeconds: 1, timeoutSeconds: 5, failureThreshold: 300}
          {{- end}}
`))

func render(tpl *template.Template, data map[string]any) string {
	var b bytes.Buffer
	data["Image"] = wlImage
	if err := tpl.Execute(&b, data); err != nil {
		panic(err)
	}
	return b.String()
}

// deploy applies a server and waits until it is ready.
func (s Server) deploy(t *testing.T) {
	t.Helper()
	if s.Replicas == 0 {
		s.Replicas = 2
	}
	apply(t, render(serverTpl, map[string]any{"S": s}))
	kind := strings.ToLower(s.Kind)
	if kind == "" {
		kind = "deployment"
	}
	rollout(t, s.NS, kind+"/"+s.Name)
}

// deploy applies a load generator and waits until it is ready.
func (l Load) deploy(t *testing.T) {
	t.Helper()
	// A -always load never starts its control server, so it gets no probe.
	apply(t, render(loadTpl, map[string]any{"L": l, "Always": slices.Contains(l.Args, "-always")}))
	rollout(t, l.NS, "deployment/"+l.Name)
}
