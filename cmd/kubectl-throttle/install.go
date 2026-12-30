// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/shirzady1934/kubectl-throttle/deploy"
	"github.com/shirzady1934/kubectl-throttle/internal/install"
	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
)

// installImage is the probe image install allows: this release's, or a
// mirror of it with the same digest given by --image. A dev build, which has
// no released image, takes --image's.
func installImage(image string) (string, error) {
	def := jobspec.DefaultImage
	_, defDigest, _ := strings.Cut(def, "@")
	_, digest, ok := strings.Cut(image, "@")
	switch {
	case !ok:
		return "", fmt.Errorf("--image %q must be a digest reference (…@sha256:…)", image)
	case deploy.IsPlaceholder(def) && deploy.IsPlaceholder(image):
		return "", fmt.Errorf("this build has no released probe image: pass --image ref@sha256:…")
	case !deploy.IsPlaceholder(def) && digest != defDigest:
		return "", fmt.Errorf("--image has digest %s, but this release's probe is %s: install allows this release's "+
			"image only (a mirror must keep the digest)", digest, defDigest)
	}
	return image, nil
}

// subjects is the observe bindings' existing subjects (read with kc, unless
// nil) with groups and users added: install adds to whom the roles are
// bound, never removes.
func subjects(ctx context.Context, kc kubernetes.Interface, groups, users []string) ([]rbacv1.Subject, error) {
	var out []rbacv1.Subject
	addAll := func(ss []rbacv1.Subject) {
		for _, s := range ss {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	if kc != nil {
		// Both bindings get the same list, so both are read: a subject in
		// either keeps its access.
		cb, err := kc.RbacV1().ClusterRoleBindings().Get(ctx, deploy.ObserveRole, metav1.GetOptions{})
		switch {
		case err == nil:
			addAll(cb.Subjects)
		case !apierrors.IsNotFound(err):
			return nil, fmt.Errorf("read the existing bindings: %w", err)
		}
		rb, err := kc.RbacV1().RoleBindings(deploy.Namespace).Get(ctx, deploy.ObserveRole, metav1.GetOptions{})
		switch {
		case err == nil:
			addAll(rb.Subjects)
		case !apierrors.IsNotFound(err):
			return nil, fmt.Errorf("read the existing bindings: %w", err)
		}
	}
	add := func(kind, name string) {
		addAll([]rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: kind, Name: name}})
	}
	for _, g := range groups {
		add("Group", g)
	}
	for _, u := range users {
		add("User", u)
	}
	return out, nil
}

// semverRe matches a release version, v<major>.<minor>.<patch>, with an
// optional pre-release suffix.
var semverRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$`)

// isRelease says whether v is a release version (not dev).
func isRelease(v string) bool { return semverRe.MatchString(v) }

// newerThan says whether release a is newer than b; a version that is not a
// release (dev) is never newer and never older. A pre-release is older than
// its release (v1.3.0-rc.1 < v1.3.0); two pre-releases of one version compare
// as strings.
func newerThan(a, b string) bool {
	ma, mb := semverRe.FindStringSubmatch(a), semverRe.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i]) // digits by the regexp
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			return x > y
		}
	}
	switch pa, pb := ma[4], mb[4]; {
	case pa == pb:
		return false
	case pa == "":
		return true // the release, over its pre-release
	case pb == "":
		return false
	default:
		return pa > pb
	}
}

// recordRelease is the release install records as the newest installed, given
// the one recorded now and this plugin's version. It refuses to roll a newer
// release's policy back unless allowDowngrade, and a build that is not a
// release (dev) never takes the record: the guard would be lost.
func recordRelease(installed, version string, allowDowngrade bool) (string, error) {
	switch {
	case newerThan(installed, version):
		if !allowDowngrade {
			return "", fmt.Errorf("release %s is installed, newer than this plugin's %s: installing would roll its "+
				"policy back; install with the newer plugin, or pass --allow-downgrade", installed, version)
		}
		return installed, nil // still the newest whose images are allowed
	case !isRelease(version) && installed != "":
		return installed, nil
	}
	return version, nil
}

func installCmd(g *global) *cobra.Command {
	var groups, users []string
	var printOnly, dry, allowDowngrade bool
	c := &cobra.Command{
		Use:   "install",
		Short: "Install the cluster side (namespace, admission policy, allowed probe image, roles) as cluster-admin",
		Long: `Applies the kubectl-throttle namespace, its admission policy, the list of allowed probe images and the
roles of deploy/rbac.yaml (docs/rbac.md), with server-side apply. The probe image of this release is added to the
allowed list next to the ones already there, so run it again after each plugin upgrade: until then the new plugin's
probes are refused, and plugins not yet upgraded keep working. --bind-group and --bind-user add to whom the observe
roles are bound; the trial role is bound per target namespace by hand (docs/rbac.md). Grant them only to people you
would trust with root on the nodes. --print writes the manifests instead, for review or GitOps; they allow only this
release's image and bind only the given subjects, so use either install or GitOps, not both, and with GitOps keep the
earlier images in the allowed list yourself until every plugin is upgraded.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if g.toolNS != deploy.Namespace {
				return fmt.Errorf("install uses the namespace %s; for --tool-namespace %s, edit the release's install.yaml "+
					"and rbac.yaml by hand", deploy.Namespace, g.toolNS)
			}
			ref, err := installImage(g.image)
			if err != nil {
				return err
			}
			if printOnly {
				// No cluster is read: --print works without a kubeconfig.
				inst, err := deploy.InstallYAML(version, []string{ref})
				if err != nil {
					return err
				}
				docs := [][]byte{inst, deploy.RBACYAML()}
				if len(groups)+len(users) > 0 {
					subj, _ := subjects(ctx, nil, groups, users) // reads no cluster: no error
					docs = append(docs, deploy.Bindings(subj))
				}
				_, err = cmd.OutOrStdout().Write(bytes.Join(docs, []byte("\n---\n")))
				return err
			}
			rc, err := g.flags.ToRESTConfig()
			if err != nil {
				return err
			}
			kc, err := kubernetes.NewForConfig(rc)
			if err != nil {
				return err
			}
			allowed, release, resourceVersion := "", version, ""
			cm, err := kc.CoreV1().ConfigMaps(deploy.Namespace).Get(ctx, deploy.ImagesConfigMap, metav1.GetOptions{})
			switch {
			case err == nil:
				allowed, resourceVersion = cm.Data[deploy.AllowedKey], cm.ResourceVersion
				if release, err = recordRelease(cm.Data[deploy.ReleaseKey], version, allowDowngrade); err != nil {
					return err
				}
			case !apierrors.IsNotFound(err):
				return fmt.Errorf("read the allowed probe images: %w", err)
			}
			inst, err := deploy.InstallYAML(release, deploy.Merge(allowed, ref))
			if err != nil {
				return err
			}
			docs := [][]byte{inst, deploy.RBACYAML()}
			if len(groups)+len(users) > 0 {
				subj, err := subjects(ctx, kc, groups, users)
				if err != nil {
					return err
				}
				docs = append(docs, deploy.Bindings(subj))
			}
			objs, err := install.Objects(bytes.Join(docs, []byte("\n---\n")))
			if err != nil {
				return err
			}
			for _, o := range objs {
				// The allowed list was read and merged above: apply it only if
				// nobody changed it since, or an image another install just
				// added would be dropped.
				if o.GetKind() == "ConfigMap" && o.GetName() == deploy.ImagesConfigMap && resourceVersion != "" {
					o.SetResourceVersion(resourceVersion)
				}
			}
			done, err := install.Apply(ctx, rc, objs, dry)
			for _, d := range done {
				fmt.Fprintln(cmd.OutOrStdout(), d)
			}
			if err == nil && !dry {
				fmt.Fprintf(cmd.OutOrStdout(), "Allowed probe images: %s\n", strings.Join(deploy.Merge(allowed, ref), " "))
			}
			return err
		},
	}
	c.Flags().StringArrayVar(&groups, "bind-group", nil, "also bind the observe roles to this group (repeatable)")
	c.Flags().StringArrayVar(&users, "bind-user", nil, "also bind the observe roles to this user (repeatable)")
	c.Flags().BoolVar(&printOnly, "print", false, "print the manifests instead of applying them")
	c.Flags().BoolVar(&dry, "dry-run", false, "send them to the API server as a dry run")
	c.Flags().BoolVar(&allowDowngrade, "allow-downgrade", false, "install even when a newer release is installed")
	c.MarkFlagsMutuallyExclusive("print", "dry-run")
	return c
}

func uninstallCmd(g *global) *cobra.Command {
	var dry bool
	c := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the cluster side, with its probe Jobs and the observe bindings, as cluster-admin",
		Long: `Deletes the observe bindings install made, then the kubectl-throttle namespace (with every probe Job in it,
and the RoleBindings made by hand there), then the admission policy and the roles: in that order, so the namespace
never exists without its policy. It refuses while a trial Lease exists: run cleanup first, which reverts trials whose
CLI died. It asks first, unless --yes. RoleBindings of the trial role made by hand in other namespaces stay.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if g.toolNS != deploy.Namespace {
				return fmt.Errorf("uninstall uses the namespace %s; for --tool-namespace %s, delete by hand", deploy.Namespace,
					g.toolNS)
			}
			objs, err := install.Objects(deploy.UninstallYAML())
			if err != nil {
				return err
			}
			rc, err := g.flags.ToRESTConfig()
			if err != nil {
				return err
			}
			kc, err := kubernetes.NewForConfig(rc)
			if err != nil {
				return err
			}
			// A trial's Lease means its pods may still run at the trial limit:
			// only its CLI or cleanup reverts them, and both need the namespace.
			leases, err := kc.CoordinationV1().Leases(deploy.Namespace).List(cmd.Context(), metav1.ListOptions{})
			switch {
			case err != nil && !apierrors.IsNotFound(err):
				return fmt.Errorf("check for trials: %w", err)
			case err == nil && len(leases.Items) > 0:
				return fmt.Errorf("trial Lease %s exists: its pods may still run at the trial limit; run kubectl throttle "+
					"cleanup (or wait for the trial to end) first", leases.Items[0].Name)
			}
			if !dry && !g.yes {
				fmt.Fprintf(cmd.ErrOrStderr(), "This deletes the %s namespace with every probe in it, the admission policy, "+
					"the roles and the observe bindings.\n", deploy.Namespace)
				if !confirm(cmd.InOrStdin(), cmd.ErrOrStderr()) {
					return fmt.Errorf("not confirmed")
				}
			}
			done, err := install.Delete(cmd.Context(), rc, install.UninstallOrder(objs), dry)
			for _, d := range done {
				fmt.Fprintln(cmd.OutOrStdout(), d)
			}
			return err
		},
	}
	c.Flags().BoolVar(&dry, "dry-run", false, "send the deletions to the API server as a dry run")
	return c
}

func confirm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Proceed? [y/N] ")
	s, _ := bufio.NewReader(in).ReadString('\n')
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes"
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the plugin version and the probe image it runs",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			img := jobspec.DefaultImage
			if deploy.IsPlaceholder(img) {
				img = "none (a dev build: pass --image ref@sha256:…)"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "kubectl-throttle %s\nprobe image: %s\n", version, img)
		},
	}
}
