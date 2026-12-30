// SPDX-License-Identifier: GPL-3.0-or-later

// Package jobspec builds the probe Job and its pod template. The template
// must match deploy/install.yaml's admission policy exactly: change both
// together.
package jobspec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/shirzady1934/kubectl-throttle/internal/probeenv"
)

// Labels and names.
const (
	AppLabel      = "app.kubernetes.io/name"
	AppName       = "kubectl-throttle"
	SessionLabel  = "kubectl-throttle/session"
	NodeLabel     = "kubectl-throttle/node"
	ContainerName = "probe"
	ProbeCommand  = "/probe"
	CgroupVolume  = "host-cgroup"
	CgroupHost    = "/sys/fs/cgroup"
	CgroupMount   = "/host/sys/fs/cgroup"
	TTLSeconds    = 3600 // the --session rebuild window
)

// DefaultImage is the probe image of this build. Release builds set it to
// the image the release signed (make dist: -X …/jobspec.DefaultImage=ref);
// other builds keep the all-zero placeholder digest, which no node can pull.
var DefaultImage = "ghcr.io/shirzady1934/kubectl-throttle-probe@sha256:0000000000000000000000000000000000000000000000000000000000000000"

// placeholderDigest is DefaultImage's digest in a build no release made.
const placeholderDigest = "@sha256:0000000000000000000000000000000000000000000000000000000000000000"

// ValidateImage requires a digest reference, so a mirror can't swap it, and
// a released one.
func ValidateImage(img string) error {
	switch {
	case !strings.Contains(img, "@sha256:"):
		return fmt.Errorf("image %q must be a digest reference (…@sha256:…)", img)
	case strings.HasSuffix(img, placeholderDigest):
		return fmt.Errorf("this build has no released probe image: pass --image ref@sha256:… (kubectl throttle version)")
	}
	return nil
}

// PodTemplate is the probe pod for one node.
func PodTemplate(cfg *probeenv.Config, image string) (corev1.PodTemplateSpec, error) {
	env, err := cfg.Encode()
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: Labels(cfg.Session, cfg.Node)},
		Spec: corev1.PodSpec{
			NodeName:                     cfg.Node,
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:    ContainerName,
				Image:   image,
				Command: []string{ProbeCommand},
				Env:     []corev1.EnvVar{{Name: probeenv.EnvName, Value: env}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("20m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
					// No CPU limit: a tool that measures throttling must
					// not be throttled itself.
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				},
				SecurityContext: SecurityContext(),
				VolumeMounts: []corev1.VolumeMount{{
					Name: CgroupVolume, MountPath: CgroupMount, ReadOnly: true,
					MountPropagation: ptr.To(corev1.MountPropagationNone),
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: CgroupVolume,
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: CgroupHost, Type: ptr.To(corev1.HostPathDirectory),
				}},
			}},
		},
	}, nil
}

// SecurityContext is the probe's: BPF and PERFMON only, read-only root.
func SecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		Privileged:               ptr.To(false),
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		RunAsUser:                ptr.To(int64(0)), // added capabilities are not effective for another UID
		RunAsNonRoot:             ptr.To(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add:  []corev1.Capability{"BPF", "PERFMON"},
		},
		// Default profiles differ by runtime version and some block bpf().
		SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
		AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
		// Ignored where SELinux is off.
		SELinuxOptions: &corev1.SELinuxOptions{Type: "spc_t"},
	}
}

// Labels of a probe pod.
func Labels(session, node string) map[string]string {
	return map[string]string{AppLabel: AppName, SessionLabel: session, NodeLabel: nodeKey(node)}
}

// nodeKey is a short, unique label value for a node: long node names that
// share a prefix would collide when cut to 63 characters.
func nodeKey(node string) string {
	h := sha256.Sum256([]byte(node))
	return hex.EncodeToString(h[:6])
}

// Name returns the Job name for a node: kt-<session>-<node prefix>-<hash>.
func Name(session, node string) string {
	prefix := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(node))
	if len(prefix) > 30 {
		prefix = prefix[:30]
	}
	return strings.Trim("kt-"+session+"-"+strings.Trim(prefix, "-")+"-"+nodeKey(node), "-")
}

// Job returns the probe Job; deadlineSeconds is only a backstop.
func Job(ns string, cfg *probeenv.Config, image string, deadlineSeconds int64) (*batchv1.Job, error) {
	tpl, err := PodTemplate(cfg, image)
	if err != nil {
		return nil, err
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: Name(cfg.Session, cfg.Node), Namespace: ns,
			Labels: Labels(cfg.Session, cfg.Node),
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(0)),
			ActiveDeadlineSeconds:   ptr.To(deadlineSeconds),
			TTLSecondsAfterFinished: ptr.To(int32(TTLSeconds)),
			Template:                tpl,
		},
	}, nil
}

// DryRunPod is the pod the Job would create, for a server-side dry run.
func DryRunPod(ns string, cfg *probeenv.Config, image string) (*corev1.Pod, error) {
	tpl, err := PodTemplate(cfg, image)
	if err != nil {
		return nil, err
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "kt-dryrun-", Namespace: ns, Labels: tpl.Labels},
		Spec:       tpl.Spec,
	}, nil
}
