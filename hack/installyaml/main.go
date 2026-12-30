// SPDX-License-Identifier: GPL-3.0-or-later

// Command installyaml writes a release's install.yaml: deploy/install.yaml
// allowing the release's probe image, as kubectl throttle install --print
// writes it.
//
//	go run ./hack/installyaml -version v1.2.3 -image ghcr.io/…@sha256:… > dist/install.yaml
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/shirzady1934/kubectl-throttle/deploy"
)

func main() {
	version := flag.String("version", "", "the release tag, e.g. v1.2.3 (required)")
	image := flag.String("image", "", "the probe image, ref@sha256:… (required)")
	flag.Parse()
	if *version == "" {
		fmt.Fprintln(os.Stderr, "installyaml: -version is required")
		os.Exit(2)
	}
	out, err := deploy.InstallYAML(*version, []string{*image})
	if err != nil {
		fmt.Fprintln(os.Stderr, "installyaml:", err)
		os.Exit(1)
	}
	_, _ = os.Stdout.Write(out)
}
