# Who should run kubectl-throttle

`deploy/rbac.yaml` ships two sets of roles.

- **observe**: the `kubectl-throttle-observe` ClusterRole (cluster-scoped reads: nodes, namespaces, workloads,
  LimitRanges, ResourceQuotas, HPAs, VPAs) and Role in the tool namespace (create pods for the dry-run preflight,
  Jobs, pod logs, events, list Leases). `patch` needs only this.
- **trial**: observe, plus the `kubectl-throttle-trial` ClusterRole (`patch pods/resize`) bound in each target
  namespace, and the `kubectl-throttle-trial` Role in the tool namespace (Leases). `cleanup` needs this.

## What the roles give

The probe can trace the kernel on its node. Anyone who can create pods in the tool namespace could otherwise run a
privileged pod on any node through `nodeName`, which is close to node root. The ValidatingAdmissionPolicy in
`deploy/install.yaml` admits only the pinned probe image with exactly its command, env name, volume and security
context, and denies ephemeral containers. That only holds if nobody can change what it checks, so **never grant**,
to anyone who isn't trusted with node root:

- `pods/exec`, `pods/attach`, pod `update`/`patch` in the tool namespace;
- write access to the `probe-images` ConfigMap (the allowed digests);
- write access to the policy and its binding.

The observe role also gives latency and throttle aggregates for every workload on every node, whatever namespaces
its holder can otherwise read, because the probe's targets are plain env values. It belongs to the platform team.
Teams that need isolation get separate tool namespaces, each with its own policy and binding.

## Upgrades

Add the new probe digest to `probe-images.allowed` (keep the old one until every user upgraded), then upgrade the
plugin. A non-default `--image` must be in the list too.
