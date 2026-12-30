// SPDX-License-Identifier: GPL-3.0-or-later

package install

import (
	"slices"
	"strings"
	"testing"

	"github.com/shirzady1934/kubectl-throttle/deploy"
)

// Uninstall takes access away first and never leaves the namespace without
// its policy: bindings, then the namespace, then the policy.
func TestUninstallOrder(t *testing.T) {
	objs, err := Objects(deploy.UninstallYAML())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, o := range UninstallOrder(objs) {
		kinds = append(kinds, o.GetKind())
	}
	at := func(k string) int { return slices.Index(kinds, k) }
	last := func(k string) int {
		for i := len(kinds) - 1; i >= 0; i-- {
			if kinds[i] == k {
				return i
			}
		}
		return -1
	}
	if last("RoleBinding") > at("Namespace") || last("ClusterRoleBinding") > at("Namespace") ||
		at("Namespace") > at("ValidatingAdmissionPolicyBinding") ||
		at("ValidatingAdmissionPolicyBinding") > at("ValidatingAdmissionPolicy") || at("Namespace") < 0 {
		t.Errorf("uninstall order %v", kinds)
	}
}

// Install applies in install.yaml's order: the policy and its binding before
// the namespace, so no failure leaves the namespace without them.
func TestInstallPolicyFirst(t *testing.T) {
	b, err := deploy.InstallYAML("v1.0.0", []string{deploy.Repository + "@sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	objs, err := Objects(b)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, o := range objs {
		kinds = append(kinds, o.GetKind())
	}
	want := []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "Namespace", "ConfigMap"}
	if !slices.Equal(kinds, want) {
		t.Errorf("install order %v, want %v", kinds, want)
	}
}
