// SPDX-License-Identifier: GPL-3.0-or-later

package patch

import (
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

const manifest = `# the app
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ads-api   # keep me
spec:
  template:
    spec:
      containers:
        - name: sidecar
          resources:
            limits: {cpu: 200m}
        - name: app
          resources:
            requests:
              cpu: "500m"    # request
            limits:
              cpu: "500m"    # the limit
              memory: 1Gi
---
apiVersion: v1
kind: Service
metadata: {name: x}
`

func q(s string) *resource.Quantity { v := resource.MustParse(s); return &v }

func TestManifestByteExact(t *testing.T) {
	edits, err := Plan([]byte(manifest), Request{Container: "app", Limit: resource.MustParse("850m"), RaiseRequest: true, LiveLimit: q("0.5")})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Apply([]byte(manifest), edits)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(manifest, `cpu: "500m"    # request`, `cpu: "850m"    # request`, 1)
	want = strings.Replace(want, `cpu: "500m"    # the limit`, `cpu: "850m"    # the limit`, 1)
	if string(out) != want {
		t.Fatalf("got\n%s", out)
	}
	d := Diff("deploy.yaml", []byte(manifest), out)
	if !strings.Contains(d, `+              cpu: "850m"    # the limit`) {
		t.Fatalf("diff\n%s", d)
	}
}

func TestFlowStyleSidecar(t *testing.T) {
	edits, err := Plan([]byte(manifest), Request{Container: "sidecar", Limit: resource.MustParse("1")})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := Apply([]byte(manifest), edits)
	if !strings.Contains(string(out), "limits: {cpu: 1}") {
		t.Fatalf("%s", out)
	}
}

func TestNotTheSource(t *testing.T) {
	_, err := Plan([]byte(manifest), Request{Container: "app", Limit: resource.MustParse("1"), LiveLimit: q("600m")})
	if !errors.Is(err, ErrNotTheSource) {
		t.Fatalf("err %v", err)
	}
}

func TestValuesKey(t *testing.T) {
	vals := "app:\n  replicas: 3\n  resources:\n    limits:\n      cpu: 1 # one core\nlist:\n  - cpu: 2\n"
	edits, err := Plan([]byte(vals), Request{Key: "app.resources.limits.cpu", Limit: resource.MustParse("1500m"), LiveLimit: q("1000m")})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := Apply([]byte(vals), edits)
	if !strings.Contains(string(out), "cpu: 1500m # one core") {
		t.Fatalf("%s", out)
	}
	edits, err = Plan([]byte(vals), Request{Key: "list[0].cpu", Limit: resource.MustParse("3")})
	if err != nil || len(edits) != 1 {
		t.Fatalf("%v %v", edits, err)
	}
	if _, err := Plan([]byte(vals), Request{Key: "app.nope", Limit: resource.MustParse("3")}); err == nil {
		t.Fatal("missing key")
	}
	if _, err := Plan([]byte("a: {{ .Values.x }}\n"), Request{Key: "a", Limit: resource.MustParse("1")}); err == nil {
		t.Fatal("templated value accepted")
	}
}

func TestMissingContainer(t *testing.T) {
	if _, err := Plan([]byte(manifest), Request{Container: "nope", Limit: resource.MustParse("1")}); err == nil {
		t.Fatal("missing container")
	}
}

func TestSameLineEdits(t *testing.T) {
	src := "kind: Deployment\nmetadata: {name: a}\nspec:\n  template:\n    spec:\n      containers:\n        - name: app\n          resources: {limits: {cpu: 1}, requests: {cpu: 1}}\n"
	edits, err := Plan([]byte(src), Request{Container: "app", Limit: resource.MustParse("1500m"), RaiseRequest: true})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Apply([]byte(src), edits)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "resources: {limits: {cpu: 1500m}, requests: {cpu: 1500m}}") {
		t.Fatalf("%s", out)
	}
}

func TestMultiDocMatchesName(t *testing.T) {
	src := "kind: Deployment\nmetadata: {name: a}\nspec: {template: {spec: {containers: [{name: app, resources: {limits: {cpu: 1}}}]}}}\n---\n" +
		"kind: Deployment\nmetadata: {name: b}\nspec: {template: {spec: {containers: [{name: app, resources: {limits: {cpu: 1}}}]}}}\n"
	edits, err := Plan([]byte(src), Request{Kind: "Deployment", Name: "b", Container: "app", Limit: resource.MustParse("2")})
	if err != nil || len(edits) != 1 || edits[0].Line != 7 {
		t.Fatalf("%+v %v", edits, err)
	}
	out, _ := Apply([]byte(src), edits)
	if !strings.Contains(string(out), "{name: a}\nspec: {template: {spec: {containers: [{name: app, resources: {limits: {cpu: 1}}}]}}}") ||
		!strings.Contains(string(out), "limits: {cpu: 2}") {
		t.Fatalf("%s", out)
	}
}

func TestDiffMergesHunks(t *testing.T) {
	a := []byte("1\n2\n3\n4\n5\n6\n7\n8\n")
	b := []byte("1\n2\nX\n4\nY\n6\n7\n8\n")
	d := Diff("f", a, b)
	if strings.Count(d, "@@") != 2 || !strings.Contains(d, "-5\n+Y") || strings.Contains(d, " 5\n") {
		t.Fatalf("%s", d)
	}
}
