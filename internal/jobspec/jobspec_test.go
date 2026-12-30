// SPDX-License-Identifier: GPL-3.0-or-later

package jobspec

import (
	"os"
	"strings"
	"testing"

	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
)

func TestJobMatchesPolicyAssumptions(t *testing.T) {
	cfg := &probeenv.Config{Session: "abc", Node: "Node_1.example"}
	j, err := Job("tool", cfg, DefaultImage, 600)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Name) > 63 || strings.ContainsAny(j.Name, "_.") {
		t.Fatalf("name %q", j.Name)
	}
	s := j.Spec.Template.Spec
	c := s.Containers[0]
	if len(s.Containers) != 1 || c.Name != "probe" || len(c.Command) != 1 || c.Command[0] != "/probe" || len(c.Args) != 0 {
		t.Fatal("container")
	}
	if len(c.Env) != 1 || c.Env[0].Name != probeenv.EnvName || c.Env[0].ValueFrom != nil {
		t.Fatal("env")
	}
	sc := c.SecurityContext
	if *sc.Privileged || !*sc.ReadOnlyRootFilesystem || *sc.RunAsUser != 0 || len(sc.Capabilities.Add) != 2 || sc.SELinuxOptions.Type != "spc_t" {
		t.Fatal("security context")
	}
	if *s.AutomountServiceAccountToken || s.HostPID || s.HostNetwork || len(s.Volumes) != 1 || !c.VolumeMounts[0].ReadOnly {
		t.Fatal("pod")
	}
	if _, ok := c.Resources.Limits["cpu"]; ok {
		t.Fatal("the probe must not have a CPU limit")
	}
	if *j.Spec.BackoffLimit != 0 || *j.Spec.TTLSecondsAfterFinished != TTLSeconds {
		t.Fatal("job")
	}
	released := "ghcr.io/x/probe@sha256:" + strings.Repeat("ab", 32)
	if ValidateImage("repo:tag") == nil || ValidateImage(released) != nil {
		t.Fatal("image validation")
	}
	// A build no release made has the placeholder digest: refused, with a
	// hint, before any Job is made.
	if err := ValidateImage(DefaultImage); err == nil || !strings.Contains(err.Error(), "--image") {
		t.Fatalf("placeholder image: %v", err)
	}
	// The install YAML pins the same names.
	b, err := os.ReadFile("../../deploy/install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"'" + ContainerName + "'", "['" + ProbeCommand + "']", "'" + probeenv.EnvName + "'", "'" + CgroupHost + "'", "'" + CgroupMount + "'", "'" + CgroupVolume + "'"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("install.yaml does not pin %s", want)
		}
	}
}

func TestJobNamesDontCollide(t *testing.T) {
	a := "gke-production-cluster-default-pool-1234abcd-aaaa"
	b := "gke-production-cluster-default-pool-1234abcd-bbbb"
	if Name("s", a) == Name("s", b) || Labels("s", a)[NodeLabel] == Labels("s", b)[NodeLabel] {
		t.Fatal("long node names sharing a prefix collide")
	}
	if len(Name("s", strings.Repeat("x", 300))) > 63 {
		t.Fatal("name too long")
	}
}
