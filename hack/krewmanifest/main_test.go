// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func sum(c byte) string { return strings.Repeat(string(c), 64) }

func TestManifest(t *testing.T) {
	sums := sum('a') + "  kubectl-throttle_v1.2.3_linux_amd64.tar.gz\n" +
		sum('b') + "  kubectl-throttle_v1.2.3_windows_amd64.tar.gz\n" +
		sum('c') + "  install.yaml\n" // not an archive: skipped
	m, err := manifest("v1.2.3", strings.NewReader(sums))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Kind     string
		Metadata struct{ Name string }
		Spec     struct {
			Version   string
			Platforms []struct {
				Selector struct{ MatchLabels map[string]string } `json:"selector"`
				URI      string
				Sha256   string
				Bin      string
				Files    []struct{ From, To string }
			}
		}
	}
	if err := yaml.Unmarshal([]byte(m), &p); err != nil {
		t.Fatalf("not YAML: %v\n%s", err, m)
	}
	if p.Kind != "Plugin" || p.Metadata.Name != "throttle" || p.Spec.Version != "v1.2.3" || len(p.Spec.Platforms) != 2 {
		t.Fatalf("manifest %+v", p)
	}
	w := p.Spec.Platforms[1]
	if w.Selector.MatchLabels["os"] != "windows" || w.Bin != "kubectl-throttle.exe" || w.Sha256 != sum('b') ||
		w.URI != repo+"/releases/download/v1.2.3/kubectl-throttle_v1.2.3_windows_amd64.tar.gz" ||
		w.Files[0].From != "kubectl-throttle_v1.2.3_windows_amd64/kubectl-throttle.exe" {
		t.Errorf("windows platform %+v", w)
	}
}

func TestManifestRefuses(t *testing.T) {
	for name, c := range map[string]struct{ version, sums string }{
		"not semver":    {"1.2.3", sum('a') + "  kubectl-throttle_1.2.3_linux_amd64.tar.gz\n"},
		"other version": {"v1.2.3", sum('a') + "  kubectl-throttle_v1.2.2_linux_amd64.tar.gz\n"},
		"no archive":    {"v1.2.3", sum('a') + "  install.yaml\n"},
		"bad sum":       {"v1.2.3", "xyz  kubectl-throttle_v1.2.3_linux_amd64.tar.gz\n"},
	} {
		if _, err := manifest(c.version, strings.NewReader(c.sums)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
