// SPDX-License-Identifier: GPL-3.0-or-later

// Package probeenv is the configuration the CLI passes to each probe. It
// travels as one JSON value in the KT_CONFIG environment variable; the
// admission policy pins env names, not values.
package probeenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// EnvName is the only env variable the probe reads.
const EnvName = "KT_CONFIG"

// Port flags; they mirror PORT_* in bpf/probe.bpf.c.
const (
	PortListen = 1
	PortSkip   = 2
	PortHealth = 4
	PortTLS    = 8
)

// Port is one port of a container and how the probe treats it.
type Port struct {
	Port  int `json:"port"`
	Flags int `json:"flags"`
}

// Container is one target container.
type Container struct {
	Name        string `json:"name"`
	ContainerID string `json:"containerID"` // runtime://id from the pod status
	Ports       []Port `json:"ports"`
	OnlyPort    int    `json:"onlyPort,omitempty"`
	// GridMilli is the grid of absolute limits for the suggestion; nil when
	// the node has no more CPUs than the limit already allows.
	GridMilli []int64 `json:"gridMilli,omitempty"`
}

// Pod is one target pod on the probe's node.
type Pod struct {
	Namespace  string      `json:"namespace"`
	Name       string      `json:"name"`
	UID        string      `json:"uid"`
	Containers []Container `json:"containers"`
}

// Config is the whole per-probe configuration.
type Config struct {
	Session        string   `json:"session"`
	Node           string   `json:"node"`
	EndWallNs      int64    `json:"endWallNs"`      // the probe exits at this API-server time
	CountStartWall int64    `json:"countStartWall"` // windows starting before it are not counted
	CountStopWall  int64    `json:"countStopWall"`  // nor those starting at or after it
	BlockNs        int64    `json:"blockNs"`
	MaxRequestNs   int64    `json:"maxRequestNs"`
	NodeAddrs      []string `json:"nodeAddrs"`
	Pods           []Pod    `json:"pods"`
	// For observe --session, which has only the probe pods to go by.
	Workload string  `json:"workload,omitempty"`
	PodLimit bool    `json:"podLimit,omitempty"` // a target pod has a pod-level CPU limit
	MaxShare float64 `json:"maxShare,omitempty"`
}

// MaxRequestCap is the largest --max-request; the histogram reaches 2^27 µs.
const MaxRequestCap = 120 * time.Second

// Validate checks the configuration before the probe acts on it.
func (c *Config) Validate() error {
	switch {
	case c.EndWallNs <= 0 || c.CountStartWall <= 0 || c.CountStopWall < c.CountStartWall:
		return errors.New("bad time window")
	case c.BlockNs <= 0:
		return errors.New("bad block length")
	case c.MaxRequestNs <= 0 || c.MaxRequestNs > int64(MaxRequestCap):
		return fmt.Errorf("max request %v out of range", time.Duration(c.MaxRequestNs))
	case len(c.Pods) == 0:
		return errors.New("no target pods")
	}
	return nil
}

// FromEnv reads the configuration from KT_CONFIG.
func FromEnv() (*Config, error) {
	v := os.Getenv(EnvName)
	if v == "" {
		return nil, fmt.Errorf("%s is empty", EnvName)
	}
	var c Config
	if err := json.Unmarshal([]byte(v), &c); err != nil {
		return nil, fmt.Errorf("%s: %w", EnvName, err)
	}
	return &c, c.Validate()
}

// Encode returns the env value.
func (c *Config) Encode() (string, error) {
	b, err := json.Marshal(c)
	return string(b), err
}
