// SPDX-License-Identifier: GPL-3.0-or-later

package cgroupfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func mk(t *testing.T, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindSystemdAndCgroupfs(t *testing.T) {
	root := t.TempDir()
	uid := "1b2c-33-44"
	pod := mk(t, root, "kubepods.slice", "kubepods-burstable.slice", "kubepods-burstable-pod1b2c_33_44.slice")
	ctr := mk(t, pod, "cri-containerd-abc123.scope")
	mk(t, ctr, "child", "grand")
	got, err := FindPod(root, uid)
	if err != nil || got != pod {
		t.Fatalf("FindPod = %q, %v", got, err)
	}
	c, err := FindContainer(pod, "containerd://abc123")
	if err != nil || c != ctr {
		t.Fatalf("FindContainer = %q, %v", c, err)
	}
	if kids := Children(ctr, 2); len(kids) != 2 {
		t.Fatalf("children %v", kids)
	}

	root2 := t.TempDir()
	pod2 := mk(t, root2, "kubepods", "besteffort", "pod"+uid)
	mk(t, pod2, "crio-conmon-def.scope")
	crio := mk(t, pod2, "crio-def.scope")
	if c, err := FindContainer(pod2, "cri-o://def"); err != nil || c != crio {
		t.Fatalf("CRI-O must not match the conmon cgroup: %q %v", c, err)
	}
	if got, err := FindPod(root2, uid); err != nil || got != pod2 {
		t.Fatalf("cgroupfs driver: %q %v", got, err)
	}
	if _, err := FindContainer(pod2, "cri-o://zzz"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err %v", err)
	}
	if _, err := FindPod(root2, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing pod")
	}
	if id, err := ID(pod2); err != nil || id == 0 {
		t.Fatal("ID")
	}
}

func TestFiles(t *testing.T) {
	d := t.TempDir()
	_ = os.WriteFile(filepath.Join(d, "cpu.max"), []byte("50000 100000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "cpu.stat"), []byte("usage_usec 123\nuser_usec 1\nnr_periods 9\nnr_throttled 4\nthrottled_usec 777\n"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "cpuset.cpus.effective"), []byte("0-3\n"), 0o644)
	m, err := ReadCPUMax(d)
	if err != nil || m.QuotaUs != 50000 || m.PeriodUs != 100000 || !m.Limited() {
		t.Fatalf("%+v %v", m, err)
	}
	if m, _ := ParseCPUMax("max 100000"); m.Limited() {
		t.Fatal("max is unlimited")
	}
	if _, err := ParseCPUMax("garbage"); err == nil {
		t.Fatal("garbage accepted")
	}
	s, err := ReadCPUStat(d)
	if err != nil || s.UsageUs != 123 || s.NrThrottled != 4 || s.ThrottledUs != 777 || s.NrPeriods != 9 {
		t.Fatalf("%+v", s)
	}
	cs, _ := ReadCpuset(d)
	if cs != "0-3" || Exclusive("0-3", "0-3") || !Exclusive("2", "0-1,3") || Exclusive("", "0-3") {
		t.Fatal("cpuset")
	}
}
