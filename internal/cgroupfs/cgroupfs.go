// SPDX-License-Identifier: GPL-3.0-or-later

// Package cgroupfs finds pods and containers in the host's cgroup v2 tree
// (mounted read-only into the probe) and reads their CPU files.
package cgroupfs

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ErrNotFound is returned when a pod or container directory is missing.
var ErrNotFound = errors.New("not found")

// FindPod returns the pod's cgroup directory under root. It accepts the
// systemd driver (kubepods-burstable-pod<uid with _>.slice) and the cgroupfs
// driver (pod<uid>).
func FindPod(root, uid string) (string, error) {
	want := []string{"pod" + uid, "pod" + strings.ReplaceAll(uid, "-", "_")}
	var found string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable branches are skipped
		}
		if !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if strings.Count(rel, string(filepath.Separator)) > 5 {
			return filepath.SkipDir
		}
		base := d.Name()
		for _, w := range want {
			if base == w || strings.HasSuffix(base, "-"+w+".slice") || base == w+".slice" {
				found = p
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("pod %s: %w", uid, ErrNotFound)
	}
	return found, nil
}

// StripRuntime turns "containerd://abc" into "abc".
func StripRuntime(containerID string) string {
	if i := strings.Index(containerID, "://"); i >= 0 {
		return containerID[i+3:]
	}
	return containerID
}

// FindContainer returns the container's directory in podDir: names like
// cri-containerd-<id>.scope, crio-<id>.scope, docker-<id>.scope or <id>.
func FindContainer(podDir, containerID string) (string, error) {
	id := StripRuntime(containerID)
	if id == "" {
		return "", fmt.Errorf("empty container ID: %w", ErrNotFound)
	}
	entries, err := os.ReadDir(podDir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.Contains(n, "conmon") {
			continue // CRI-O's monitor process, not the container
		}
		if n == id || strings.HasSuffix(n, "-"+id+".scope") || strings.HasSuffix(n, "-"+id) {
			return filepath.Join(podDir, n), nil
		}
	}
	return "", fmt.Errorf("container %s in %s: %w", id, podDir, ErrNotFound)
}

// Children returns subdirectories of dir up to depth levels deep; processes
// can sit in a child of the container's cgroup.
func Children(dir string, depth int) []string {
	if depth == 0 {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			c := filepath.Join(dir, e.Name())
			out = append(out, c)
			out = append(out, Children(c, depth-1)...)
		}
	}
	return out
}

// ID returns the cgroup ID: the kernfs node ID, which is the directory's
// inode number on cgroup v2.
func ID(dir string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return 0, err
	}
	return st.Ino, nil
}

// CPUMax is a cgroup's bandwidth limit; QuotaUs < 0 means "max".
type CPUMax struct {
	QuotaUs  int64
	PeriodUs int64
}

// Limited reports whether a quota is set.
func (m CPUMax) Limited() bool { return m.QuotaUs >= 0 }

// ReadCPUMax reads cpu.max.
func ReadCPUMax(dir string) (CPUMax, error) {
	b, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
	if err != nil {
		return CPUMax{}, err
	}
	return ParseCPUMax(string(b))
}

// ParseCPUMax parses "max 100000" or "50000 100000".
func ParseCPUMax(s string) (CPUMax, error) {
	f := strings.Fields(s)
	if len(f) != 2 {
		return CPUMax{}, fmt.Errorf("cpu.max %q", s)
	}
	period, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return CPUMax{}, err
	}
	if f[0] == "max" {
		return CPUMax{QuotaUs: -1, PeriodUs: period}, nil
	}
	q, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return CPUMax{}, err
	}
	return CPUMax{QuotaUs: q, PeriodUs: period}, nil
}

// ReadCPUMaxBurst reads cpu.max.burst (µs); absent on older kernels.
func ReadCPUMaxBurst(dir string) (int64, error) {
	b, err := os.ReadFile(filepath.Join(dir, "cpu.max.burst"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

// CPUStat holds the cpu.stat fields the probe uses.
type CPUStat struct {
	UsageUs     int64
	NrThrottled int64
	ThrottledUs int64
	NrPeriods   int64
}

// ReadCPUStat reads cpu.stat.
func ReadCPUStat(dir string) (CPUStat, error) {
	f, err := os.Open(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return CPUStat{}, err
	}
	defer f.Close()
	var s CPUStat
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "usage_usec":
			s.UsageUs = n
		case "nr_throttled":
			s.NrThrottled = n
		case "throttled_usec":
			s.ThrottledUs = n
		case "nr_periods":
			s.NrPeriods = n
		}
	}
	return s, sc.Err()
}

// ReadCpuset reads cpuset.cpus.effective, trimmed.
func ReadCpuset(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "cpuset.cpus.effective"))
	return strings.TrimSpace(string(b)), err
}

// Exclusive reports whether a target's effective cpuset differs from the
// shared pool, taken as the cpuset of the Burstable probe itself.
func Exclusive(targetCpuset, sharedCpuset string) bool {
	return targetCpuset != "" && sharedCpuset != "" && targetCpuset != sharedCpuset
}
