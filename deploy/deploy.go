// SPDX-License-Identifier: GPL-3.0-or-later

// Package deploy is the cluster side of the tool, built into the plugin: the
// tool namespace with its admission policy and allowed probe images
// (install.yaml), and the roles of the people who run it (rbac.yaml).
package deploy

import (
	"bytes"
	_ "embed"
	"fmt"
	"regexp"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

//go:embed install.yaml
var install []byte

//go:embed rbac.yaml
var rbac []byte

const (
	// Namespace is the tool namespace install.yaml makes.
	Namespace = "kubectl-throttle"
	// ImagesConfigMap holds the allowed probe images, space-separated under
	// AllowedKey, and the newest release installed under ReleaseKey.
	ImagesConfigMap = "probe-images"
	AllowedKey      = "allowed"
	ReleaseKey      = "release"
	// ObserveRole names the observe ClusterRole and Role, which install
	// binds; the trial roles are bound per target namespace (docs/rbac.md).
	ObserveRole = "kubectl-throttle-observe"
	// Repository is the probe image's repository.
	Repository = "ghcr.io/shirzady1934/kubectl-throttle-probe"
	// Placeholder is the digest of a build that no release made.
	Placeholder = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

// allowedLine is install.yaml's allowed-images line, which install fills in.
var allowedLine = regexp.MustCompile(`(?m)^  allowed: ".*"$`)

// digestRef is an image reference pinned by digest.
var digestRef = regexp.MustCompile(`^[^@\s"]+@sha256:[0-9a-f]{64}$`)

// IsPlaceholder reports whether ref is the image of a build no release made.
func IsPlaceholder(ref string) bool { return strings.HasSuffix(ref, "@"+Placeholder) }

// InstallYAML is install.yaml allowing exactly the probe images refs, in
// order, and recording release as the newest installed.
func InstallYAML(release string, refs []string) ([]byte, error) {
	if len(refs) == 0 {
		return nil, fmt.Errorf("no probe image to allow")
	}
	for _, r := range refs {
		if !digestRef.MatchString(r) || IsPlaceholder(r) {
			return nil, fmt.Errorf("%q is not a released probe image (ref@sha256:<64 hex>)", r)
		}
	}
	if len(allowedLine.FindAll(install, -1)) != 1 {
		return nil, fmt.Errorf("install.yaml has no allowed-images line")
	}
	line := fmt.Appendf(nil, "  %s: %q\n  %s: %q", AllowedKey, strings.Join(refs, " "), ReleaseKey, release)
	return allowedLine.ReplaceAllLiteral(install, line), nil
}

// Merge is the allowed list after an install of ref: the images allowed now,
// without the placeholder, then ref if it is new. An install never removes an
// image, so plugins not yet upgraded keep working.
func Merge(allowed, ref string) []string {
	var out []string
	for r := range strings.FieldsSeq(allowed) {
		if !IsPlaceholder(r) && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	if !slices.Contains(out, ref) {
		out = append(out, ref)
	}
	return out
}

// RBACYAML is rbac.yaml.
func RBACYAML() []byte { return bytes.Clone(rbac) }

// Bindings binds the observe roles to subjects: a ClusterRoleBinding and a
// RoleBinding in the tool namespace, as YAML. With no subjects they carry
// only their names (what uninstall deletes).
func Bindings(subjects []rbacv1.Subject) []byte {
	ref := func(kind string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: ObserveRole}
	}
	objs := []any{
		&rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: ObserveRole},
			RoleRef:    ref("ClusterRole"), Subjects: subjects,
		},
		&rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: ObserveRole, Namespace: Namespace},
			RoleRef:    ref("Role"), Subjects: subjects,
		},
	}
	var docs [][]byte
	for _, o := range objs {
		b, err := yaml.Marshal(o)
		if err != nil {
			panic(err) // a fixed struct always marshals
		}
		docs = append(docs, b)
	}
	return bytes.Join(docs, []byte("---\n"))
}

// UninstallYAML lists every object install makes, by name: what uninstall
// deletes.
func UninstallYAML() []byte {
	return bytes.Join([][]byte{install, rbac, Bindings(nil)}, []byte("\n---\n"))
}
