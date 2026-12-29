// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e

package suite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const manifest = `# The api service.
apiVersion: v1
kind: Service
metadata:
  name: api
spec:
  ports:
    - port: 80
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: other   # same container name, must not change
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            limits:
              cpu: 300m
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: app
          image: x
          resources:
            requests:
              cpu: 50m    # scheduling
            limits:
              cpu: CURRENT  # tuned by hand
              memory: 128Mi
`

func TestA_Patch(t *testing.T) {
	t.Parallel()
	ns := namespace(t, "patch")
	Server{NS: ns, Name: "api", Replicas: 1, Limit: "300m"}.deploy(t)
	Server{NS: ns, Name: "gua", Replicas: 1, Limit: "300m", Guaranteed: true}.deploy(t)
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("manifest", func(t *testing.T) {
		orig := strings.Replace(manifest, "CURRENT", "300m", 1)
		f := write("deploy.yaml", orig)
		out, errs, err := kt(t, "-n", ns, "patch", "deploy/api", "-f", f, "--limit", "500m")
		if err != nil {
			t.Fatalf("%v\n%s", err, errs)
		}
		if !strings.Contains(out, "-              cpu: 300m  # tuned by hand") || !strings.Contains(out, "+              cpu: 500m  # tuned by hand") {
			t.Errorf("diff does not change the api limit:\n%s", out)
		}
		if read(f) != orig {
			t.Errorf("file written without --write")
		}
		if _, errs, err := kt(t, "-n", ns, "patch", "deploy/api", "-f", f, "--limit", "500m", "--write"); err != nil {
			t.Fatalf("%v\n%s", err, errs)
		}
		want := strings.Replace(manifest, "CURRENT", "500m", 1)
		if got := read(f); got != want {
			t.Errorf("--write changed more than the one value:\n%s", got)
		}
	})

	t.Run("quantity spelled differently", func(t *testing.T) {
		f := write("q.yaml", strings.Replace(manifest, "CURRENT", "0.3", 1))
		if _, errs, err := kt(t, "-n", ns, "patch", "deploy/api", "-f", f, "--limit", "1", "--write"); err != nil {
			t.Fatalf("0.3 is 300m: %v\n%s", err, errs)
		}
		if got := read(f); !strings.Contains(got, "cpu: 1  # tuned by hand") {
			t.Errorf("not patched:\n%s", got)
		}
	})

	t.Run("not the source", func(t *testing.T) {
		f := write("stale.yaml", strings.Replace(manifest, "CURRENT", "200m", 1))
		_, errs, err := kt(t, "-n", ns, "patch", "deploy/api", "-f", f, "--limit", "500m", "--write")
		if err == nil || !strings.Contains(errs, "differs from the live value") {
			t.Errorf("patched a file whose value is not the live one: err %v, stderr %q", err, errs)
		}
		if read(f) != strings.Replace(manifest, "CURRENT", "200m", 1) {
			t.Errorf("file changed after a refusal")
		}
	})

	t.Run("helm values", func(t *testing.T) {
		vals := "# values\napp:\n  replicas: 2\n  resources:\n    limits:\n      cpu: \"300m\" # see runbook\n      memory: 128Mi\n"
		f := write("values.yaml", vals)
		if _, errs, err := kt(t, "-n", ns, "patch", "deploy/api", "-f", f, "--key", "app.resources.limits.cpu", "--limit", "750m", "--write"); err != nil {
			t.Fatalf("%v\n%s", err, errs)
		}
		if got, want := read(f), strings.Replace(vals, `"300m"`, `"750m"`, 1); got != want {
			t.Errorf("values:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("guaranteed raises the request", func(t *testing.T) {
		g := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: gua\nspec:\n  template:\n    spec:\n      containers:\n        - name: app\n          resources:\n            requests: {cpu: 300m, memory: 64Mi}\n            limits: {cpu: 300m, memory: 64Mi}\n"
		f := write("gua.yaml", g)
		if _, errs, err := kt(t, "-n", ns, "patch", "deploy/gua", "-f", f, "--limit", "1", "--write"); err != nil {
			t.Fatalf("%v\n%s", err, errs)
		}
		if got := read(f); strings.Count(got, "cpu: 1,") != 2 {
			t.Errorf("request and limit not both raised:\n%s", got)
		}
		v := write("gv.yaml", "app:\n  resources:\n    limits:\n      cpu: 300m\n")
		_, errs, err := kt(t, "-n", ns, "patch", "deploy/gua", "-f", v, "--key", "app.resources.limits.cpu", "--limit", "1")
		if err == nil || !strings.Contains(errs, "--request-key") {
			t.Errorf("Guaranteed values without --request-key: err %v, stderr %q", err, errs)
		}
	})
}
