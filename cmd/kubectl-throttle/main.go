// SPDX-License-Identifier: GPL-3.0-or-later

// Command kubectl-throttle measures how much of a workload's p99 overlaps
// CPU-limit throttling, suggests a limit, tests it with an A/B in-place
// resize, and writes it into manifests.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	authnv1 "k8s.io/api/authentication/v1"

	"github.com/shirzady1934/kubectl-throttle/internal/cleanup"
	"github.com/shirzady1934/kubectl-throttle/internal/jobspec"
	"github.com/shirzady1934/kubectl-throttle/internal/observe"
	"github.com/shirzady1934/kubectl-throttle/internal/patch"
	"github.com/shirzady1934/kubectl-throttle/internal/resolve"
	"github.com/shirzady1934/kubectl-throttle/internal/trial"
)

// version is set by release builds (make dist): -X main.version=v1.2.3.
var version = "dev"

type global struct {
	flags  *genericclioptions.ConfigFlags
	toolNS string
	image  string
	output string
	yes    bool
}

func (g *global) clients() (resolve.Clients, string, error) {
	cfg, err := g.flags.ToRESTConfig()
	if err != nil {
		return resolve.Clients{}, "", err
	}
	// One probe per node means per-node calls; the client-go default of
	// 5 requests per second would spend the attach budget on a big cluster.
	cfg.QPS, cfg.Burst = 50, 100
	kc, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return resolve.Clients{}, "", err
	}
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return resolve.Clients{}, "", err
	}
	ns, _, err := g.flags.ToRawKubeConfigLoader().Namespace()
	if err != nil {
		return resolve.Clients{}, "", err
	}
	return resolve.Clients{Kube: kc, Dynamic: dc}, ns, nil
}

func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func main() {
	g := &global{flags: genericclioptions.NewConfigFlags(true)}
	root := &cobra.Command{
		Use:          "kubectl-throttle",
		Short:        "Is the CPU limit hurting this workload's p99, what should it be, and does the fix work?",
		SilenceUsage: true,
	}
	g.flags.AddFlags(root.PersistentFlags())
	root.PersistentFlags().StringVar(&g.toolNS, "tool-namespace", "kubectl-throttle", "the dedicated namespace the probes run in")
	root.PersistentFlags().StringVar(&g.image, "image", jobspec.DefaultImage, "probe image, as a digest reference")
	root.PersistentFlags().StringVarP(&g.output, "output", "o", "table", "table or json")
	root.PersistentFlags().BoolVar(&g.yes, "yes", false, "don't ask before changing anything")

	root.AddCommand(observeCmd(g), trialCmd(g), patchCmd(g), cleanupCmd(g), installCmd(g), uninstallCmd(g), versionCmd())
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func observeCmd(g *global) *cobra.Command {
	o := observe.Options{}
	var session string
	cmd := &cobra.Command{
		Use:   "observe <workload>",
		Short: "Measure how much of each port's p99 overlaps throttling; suggest a limit",
		Args: func(cmd *cobra.Command, args []string) error {
			if session != "" {
				return cobra.NoArgs(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := g.clients()
			if err != nil {
				return err
			}
			ctx, stop := signalCtx()
			defer stop()
			o.Namespace, o.ToolNS, o.Image, o.Output = ns, g.toolNS, g.image, g.output
			o.Out, o.Log = os.Stdout, os.Stderr
			if session != "" {
				o.MaxShareSet = cmd.Flags().Changed("max-share")
				return observe.Rebuild(ctx, c.Kube, o, session)
			}
			o.Workload = args[0]
			return observe.Run(ctx, c, o)
		},
	}
	f := cmd.Flags()
	f.DurationVar(&o.For, "for", 5*time.Minute, "how long to count")
	f.StringVar(&o.Container, "container", "", "only this container (default: every container with a CPU limit)")
	f.IntVar(&o.Port, "port", 0, "only this port (default: every listening port except gRPC/HTTP2 and metrics ports)")
	f.Float64Var(&o.MaxShare, "max-share", 0.10, "throttle share of the p99 tail that makes a port suspect (0.01–1)")
	f.DurationVar(&o.MaxRequest, "max-request", 30*time.Second, "longer windows (streams, websockets) are left out; at most 120s")
	f.StringVar(&session, "session", "", "rebuild the report of a finished session")
	return cmd
}

func trialCmd(g *global) *cobra.Command {
	o := trial.Options{}
	cmd := &cobra.Command{
		Use:   "trial <workload> --limit X",
		Short: "Raise the CPU limit in place on half the pods and measure the p99 change against the other half",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := g.clients()
			if err != nil {
				return err
			}
			ctx, stop := signalCtx()
			defer stop()
			o.Namespace, o.ToolNS, o.Image, o.Output, o.Yes = ns, g.toolNS, g.image, g.output, g.yes
			o.Workload = args[0]
			o.SeedSet = cmd.Flags().Changed("seed")
			o.In, o.Out, o.Log = os.Stdin, os.Stdout, os.Stderr
			o.User = whoami(ctx, c.Kube)
			return trial.Run(ctx, c, o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.Container, "container", "", "the container to resize (required when several have a CPU limit)")
	f.StringVar(&o.Limit, "limit", "", "the new CPU limit, above the current one")
	f.DurationVar(&o.For, "for", 10*time.Minute, "how long to measure after the resize")
	f.DurationVar(&o.Baseline, "baseline", 5*time.Minute, "how long to measure before the resize (at least 1m, rounded up to 10s)")
	f.IntVar(&o.Port, "port", 0, "only this port")
	f.DurationVar(&o.MaxRequest, "max-request", 30*time.Second, "longer windows are left out; at most 120s")
	f.BoolVar(&o.Keep, "keep", false, "keep the new limit on the resized pods afterwards")
	f.Uint64Var(&o.Seed, "seed", 0, "seed for the arms and the bootstrap (default: random, printed)")
	f.BoolVar(&o.Force, "force", false, "run even when a VPA targets the workload")
	_ = cmd.MarkFlagRequired("limit")
	return cmd
}

func whoami(ctx context.Context, kc kubernetes.Interface) string {
	r, err := kc.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil || r.Status.UserInfo.Username == "" {
		return "unknown"
	}
	return r.Status.UserInfo.Username
}

func patchCmd(g *global) *cobra.Command {
	var (
		container, file, key, requestKey, limit string
		write                                   bool
	)
	cmd := &cobra.Command{
		Use:   "patch <workload> -f <file> --limit X",
		Short: "Write the new CPU limit into a manifest or Helm values file (prints the diff)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, ns, err := g.clients()
			if err != nil {
				return err
			}
			ctx, stop := signalCtx()
			defer stop()
			q, err := resource.ParseQuantity(limit)
			if err != nil {
				return fmt.Errorf("--limit: %w", err)
			}
			owner, err := c.Owner(ctx, ns, args[0])
			if err != nil {
				return err
			}
			if owner.Template == nil {
				return errors.New("patch needs a workload with a pod template")
			}
			if _, ok := resolve.PodCPULimit(&owner.Template.Spec); ok {
				return errors.New("the workload has a pod-level CPU limit: container limits may not exceed it")
			}
			if container == "" {
				var limited []string
				for _, ct := range owner.Template.Spec.Containers {
					if resolve.CPULimitMilli(&ct) > 0 {
						limited = append(limited, ct.Name)
					}
				}
				if len(limited) != 1 {
					return fmt.Errorf("pass --container (containers with a CPU limit: %v)", limited)
				}
				container = limited[0]
			}
			req := patch.Request{Container: container, Limit: q, Key: key, RequestKey: requestKey,
				Kind: owner.Kind, Name: owner.Name}
			for _, ct := range owner.Template.Spec.Containers {
				if ct.Name != container {
					continue
				}
				if l, ok := ct.Resources.Limits["cpu"]; ok {
					req.LiveLimit = &l
					if r, ok := ct.Resources.Requests["cpu"]; ok && r.Cmp(l) == 0 {
						req.RaiseRequest = true // Guaranteed: keep request == limit
					}
				}
			}
			if req.LiveLimit == nil {
				return fmt.Errorf("container %s has no CPU limit in the live template", container)
			}
			src, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			edits, err := patch.Plan(src, req)
			if err != nil {
				if errors.Is(err, patch.ErrNotTheSource) {
					return fmt.Errorf("%w; set %s: resources.limits.cpu: %s where the live value comes from (a Kustomize patch or an Argo CD parameter may win)", err, container, q.String())
				}
				return err
			}
			out, err := patch.Apply(src, edits)
			if err != nil {
				return err
			}
			fmt.Print(patch.Diff(file, src, out))
			if !write {
				fmt.Fprintln(os.Stderr, "(not written; pass --write)")
				return nil
			}
			return os.WriteFile(file, out, 0o644)
		},
	}
	f := cmd.Flags()
	f.StringVar(&container, "container", "", "the container (required when several have a CPU limit)")
	f.StringVarP(&file, "file", "f", "", "the manifest or Helm values file")
	f.StringVar(&key, "key", "", "for Helm values: the path of the CPU limit, e.g. app.resources.limits.cpu")
	f.StringVar(&requestKey, "request-key", "", "for Helm values of Guaranteed pods: the path of the CPU request")
	f.StringVar(&limit, "limit", "", "the new CPU limit")
	f.BoolVar(&write, "write", false, "write the file (default: print the diff only)")
	_ = cmd.MarkFlagRequired("file")
	_ = cmd.MarkFlagRequired("limit")
	return cmd
}

func cleanupCmd(g *global) *cobra.Command {
	o := cleanup.Options{}
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Delete finished probe Jobs past their 1h rebuild window and stale trial Leases; revert trials whose Lease expired",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := g.clients()
			if err != nil {
				return err
			}
			ctx, stop := signalCtx()
			defer stop()
			o.ToolNS, o.Yes = g.toolNS, g.yes
			o.In, o.Out = os.Stdin, os.Stdout
			return cleanup.Run(ctx, c.Kube, o)
		},
	}
	cmd.Flags().StringVar(&o.Session, "session", "", "only this session: also deletes its running probe Jobs and reverts a live trial")
	cmd.Flags().BoolVar(&o.DryRun, "dry-run", false, "print what would be done")
	return cmd
}
