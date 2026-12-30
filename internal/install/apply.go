// SPDX-License-Identifier: GPL-3.0-or-later

// Package install applies and deletes the cluster side the plugin carries
// (package deploy): the tool namespace, its admission policy, the allowed
// probe images and the roles.
package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
)

// Manager is the field manager of everything install applies.
const Manager = "kubectl-throttle"

// Objects decodes multi-document YAML into objects, in order.
func Objects(docs []byte) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(docs), 4096)
	for {
		var o unstructured.Unstructured
		if err := dec.Decode(&o.Object); err != nil {
			if errors.Is(err, io.EOF) {
				return objs, nil
			}
			return nil, err
		}
		if len(o.Object) > 0 {
			objs = append(objs, &o)
		}
	}
}

func clients(rc *rest.Config) (*dynamic.DynamicClient, meta.RESTMapper, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return nil, nil, err
	}
	return dyn, restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc)), nil
}

func resourceFor(dyn dynamic.Interface, mapper meta.RESTMapper, o *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
	gvk := o.GroupVersionKind()
	m, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", gvk.Kind, o.GetName(), err)
	}
	if m.Scope.Name() == meta.RESTScopeNameNamespace {
		return dyn.Resource(m.Resource).Namespace(o.GetNamespace()), nil
	}
	return dyn.Resource(m.Resource), nil
}

// Apply creates or updates the objects with server-side apply, in order, and
// returns one line per object. In a dry run, an object in a namespace that
// the same objects create and that does not exist yet is not sent (the API
// server would refuse it): its line says so.
func Apply(ctx context.Context, rc *rest.Config, objs []*unstructured.Unstructured, dryRun bool) ([]string, error) {
	dyn, mapper, err := clients(rc)
	if err != nil {
		return nil, err
	}
	suffix := ""
	missing := map[string]bool{} // namespace → created by objs and not there yet
	if dryRun {
		suffix = " (dry run)"
		nsRes := dyn.Resource(corev1.SchemeGroupVersion.WithResource("namespaces"))
		for _, o := range objs {
			if o.GetKind() == "Namespace" {
				_, err := nsRes.Get(ctx, o.GetName(), metav1.GetOptions{})
				missing[o.GetName()] = apierrors.IsNotFound(err)
			}
		}
	}
	// Every object's API first: a cluster that does not serve one (a
	// ValidatingAdmissionPolicy before Kubernetes 1.30) fails before anything
	// is written.
	res := make([]dynamic.ResourceInterface, len(objs))
	for i, o := range objs {
		if res[i], err = resourceFor(dyn, mapper, o); err != nil {
			return nil, err
		}
	}
	var done []string
	for i, o := range objs {
		what := o.GetKind() + " " + name(o)
		if missing[o.GetNamespace()] {
			done = append(done, fmt.Sprintf("%s not checked: its namespace does not exist yet%s", what, suffix))
			continue
		}
		r := res[i]
		opts := metav1.ApplyOptions{FieldManager: Manager, Force: true}
		if dryRun {
			opts.DryRun = []string{metav1.DryRunAll}
		}
		if _, err := r.Apply(ctx, o.GetName(), o, opts); err != nil {
			return done, fmt.Errorf("apply %s: %w", what, err)
		}
		done = append(done, fmt.Sprintf("%s applied%s", what, suffix))
	}
	return done, nil
}

// UninstallOrder is the order uninstall deletes the objects in, so the tool
// namespace never exists without its admission policy: the bindings that let
// people run sessions, then the namespace (a terminating namespace admits no
// new pod), then the policy binding and the policy, then the rest (the
// ConfigMap goes with the namespace; the roles). The order within a group is
// kept.
func UninstallOrder(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	rank := func(o *unstructured.Unstructured) int {
		switch o.GetKind() {
		case "ClusterRoleBinding", "RoleBinding":
			return 0
		case "Namespace":
			return 1
		case "ValidatingAdmissionPolicyBinding":
			return 2
		case "ValidatingAdmissionPolicy":
			return 3
		}
		return 4
	}
	out := slices.Clone(objs)
	slices.SortStableFunc(out, func(a, b *unstructured.Unstructured) int { return rank(a) - rank(b) })
	return out
}

// Delete deletes the objects in order and returns one line per object; one
// already gone is reported as such. Stop at the first error: a later object
// may be what keeps an earlier one safe.
func Delete(ctx context.Context, rc *rest.Config, objs []*unstructured.Unstructured, dryRun bool) ([]string, error) {
	dyn, mapper, err := clients(rc)
	if err != nil {
		return nil, err
	}
	opts, suffix := metav1.DeleteOptions{}, ""
	if dryRun {
		opts.DryRun, suffix = []string{metav1.DryRunAll}, " (dry run)"
	}
	var done []string
	for _, o := range objs {
		what := o.GetKind() + " " + name(o)
		r, err := resourceFor(dyn, mapper, o)
		if err != nil {
			return done, err
		}
		switch err := r.Delete(ctx, o.GetName(), opts); {
		case apierrors.IsNotFound(err):
			done = append(done, fmt.Sprintf("%s already gone%s", what, suffix))
		case err != nil:
			return done, fmt.Errorf("delete %s: %w", what, err)
		default:
			done = append(done, fmt.Sprintf("%s deleted%s", what, suffix))
		}
	}
	return done, nil
}

func name(o *unstructured.Unstructured) string {
	if ns := o.GetNamespace(); ns != "" {
		return ns + "/" + o.GetName()
	}
	return o.GetName()
}
