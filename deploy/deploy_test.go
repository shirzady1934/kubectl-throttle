// SPDX-License-Identifier: GPL-3.0-or-later

package deploy

import (
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var (
	refA = Repository + "@sha256:" + strings.Repeat("a", 64)
	refB = "mirror.example/probe@sha256:" + strings.Repeat("b", 64)
)

// configMap returns the data of install.yaml's probe-images ConfigMap.
func configMap(t *testing.T, b []byte) map[string]string {
	t.Helper()
	for doc := range strings.SplitSeq(string(b), "\n---\n") {
		var o struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		}
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("not YAML: %v", err)
		}
		if o.Kind == "ConfigMap" && o.Metadata.Name == ImagesConfigMap {
			return o.Data
		}
	}
	t.Fatal("no probe-images ConfigMap")
	return nil
}

func TestInstallYAMLAllowsExactlyTheImages(t *testing.T) {
	b, err := InstallYAML("v1.2.3", []string{refA, refB})
	if err != nil {
		t.Fatal(err)
	}
	d := configMap(t, b)
	if d[AllowedKey] != refA+" "+refB || d[ReleaseKey] != "v1.2.3" {
		t.Errorf("data %v", d)
	}
	if strings.Contains(string(b), Placeholder) {
		t.Error("the placeholder is still allowed")
	}
}

func TestInstallYAMLRefusesNonReleaseImages(t *testing.T) {
	for _, refs := range [][]string{nil, {Repository + "@" + Placeholder}, {"repo:tag"}, {`x@sha256:` + strings.Repeat("a", 63)}, {`a" b@sha256:` + strings.Repeat("a", 64)}} {
		if _, err := InstallYAML("v1.0.0", refs); err == nil {
			t.Errorf("%q accepted", refs)
		}
	}
}

func TestMergeKeepsEveryImageOnce(t *testing.T) {
	ph := Repository + "@" + Placeholder
	cases := []struct {
		allowed, ref string
		want         []string
	}{
		{"", refA, []string{refA}},
		{ph, refA, []string{refA}},                      // the placeholder goes
		{refA, refB, []string{refA, refB}},              // the earlier release stays
		{refA + " " + refB, refA, []string{refA, refB}}, // no duplicate, order kept
		{" " + refB + "  " + refB + " ", refA, []string{refB, refA}},
	}
	for _, c := range cases {
		if got := Merge(c.allowed, c.ref); !slices.Equal(got, c.want) {
			t.Errorf("Merge(%q, %q) = %q, want %q", c.allowed, c.ref, got, c.want)
		}
	}
}

func TestUninstallListsEveryObjectByName(t *testing.T) {
	var kinds []string
	for doc := range strings.SplitSeq(string(UninstallYAML()), "\n---\n") {
		var o struct {
			Kind     string                `json:"kind"`
			Metadata struct{ Name string } `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("not YAML: %v", err)
		}
		if o.Kind != "" {
			if o.Metadata.Name == "" {
				t.Errorf("a %s without a name", o.Kind)
			}
			kinds = append(kinds, o.Kind)
		}
	}
	for _, k := range []string{"Namespace", "ConfigMap", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "ClusterRole", "Role", "ClusterRoleBinding", "RoleBinding"} {
		if !slices.Contains(kinds, k) {
			t.Errorf("uninstall misses the %s (has %v)", k, kinds)
		}
	}
}
