// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/shirzady1934/kubectl-throttle/deploy"
	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
)

func TestInstallImage(t *testing.T) {
	rel := deploy.Repository + "@sha256:" + strings.Repeat("a", 64)
	mirror := "mirror.example/probe@sha256:" + strings.Repeat("a", 64)
	other := deploy.Repository + "@sha256:" + strings.Repeat("b", 64)
	placeholder := deploy.Repository + "@" + deploy.Placeholder
	defer func(d string) { jobspec.DefaultImage = d }(jobspec.DefaultImage)

	jobspec.DefaultImage = placeholder // a dev build
	if _, err := installImage(placeholder); err == nil {
		t.Error("a dev build installed the placeholder")
	}
	if got, err := installImage(other); err != nil || got != other {
		t.Errorf("dev build with --image: %q, %v", got, err)
	}

	jobspec.DefaultImage = rel // a release build
	for img, ok := range map[string]bool{rel: true, mirror: true, other: false, "repo:tag": false} {
		got, err := installImage(img)
		if ok && (err != nil || got != img) || !ok && err == nil {
			t.Errorf("release build, --image %s: %q, %v", img, got, err)
		}
	}
}

func TestNewerThan(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v1.2.4", "v1.2.3", true}, {"v1.10.0", "v1.9.9", true}, {"v2.0.0", "v1.99.99", true},
		{"v1.2.3", "v1.2.3", false}, {"v1.2.3", "v1.2.4", false},
		{"dev", "v1.0.0", false}, {"v1.0.0", "dev", false}, {"", "v1.0.0", false},
		{"v1.2.3-rc.1", "v1.2.2", true},
		{"v1.3.0", "v1.3.0-rc.1", true}, {"v1.3.0-rc.1", "v1.3.0", false},
		{"v1.3.0-rc.2", "v1.3.0-rc.1", true}, {"v1.3.0junk", "v1.0.0", false},
	} {
		if got := newerThan(c.a, c.b); got != c.want {
			t.Errorf("newerThan(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// install adds to whom the observe roles are bound, never removes.
func TestSubjectsAdd(t *testing.T) {
	existing := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "sre"}
	kc := fake.NewClientset(&rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: deploy.ObserveRole}, Subjects: []rbacv1.Subject{existing},
	})
	got, err := subjects(context.Background(), kc, []string{"sre", "platform"}, []string{"ana"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != existing || got[1].Name != "platform" || got[2].Kind != "User" {
		t.Errorf("subjects %v", got)
	}
	got, err = subjects(context.Background(), fake.NewClientset(), []string{"g"}, nil)
	if err != nil || len(got) != 1 {
		t.Errorf("no binding yet: %v, %v", got, err)
	}
}

func TestRecordRelease(t *testing.T) {
	for _, c := range []struct {
		installed, version string
		allow              bool
		want               string // "" means refused
	}{
		{"", "v1.0.0", false, "v1.0.0"},
		{"v1.0.0", "v1.1.0", false, "v1.1.0"},
		{"v1.4.0", "v1.2.0", false, ""},      // a downgrade is refused
		{"v1.4.0", "v1.2.0", true, "v1.4.0"}, // allowed, the record stays the newest
		{"v1.4.0", "dev", false, "v1.4.0"},   // a dev build keeps the record...
		{"v1.4.0", "v1.4.0-rc.1", false, ""}, // ...and an rc can't roll its release back
		{"", "dev", false, "dev"},
		{"dev", "v1.0.0", false, "v1.0.0"},
	} {
		got, err := recordRelease(c.installed, c.version, c.allow)
		if c.want == "" && err == nil || c.want != "" && (err != nil || got != c.want) {
			t.Errorf("recordRelease(%q, %q, %v) = %q, %v; want %q", c.installed, c.version, c.allow, got, err, c.want)
		}
	}
	// After a dev build's install, a downgrade is still refused.
	rec, _ := recordRelease("v1.4.0", "dev", false)
	if _, err := recordRelease(rec, "v1.2.0", false); err == nil {
		t.Error("a dev build's install lost the downgrade guard")
	}
}
