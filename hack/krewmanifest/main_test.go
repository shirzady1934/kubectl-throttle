// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	texttemplate "text/template"

	"sigs.k8s.io/yaml"
)

func sum(c byte) string { return strings.Repeat(string(c), 64) }

// allSums is a SHA256SUMS of every platform's archive of version, sum i
// for the i-th platform, plus a file that is not an archive.
func allSums(version string) string {
	var b strings.Builder
	for i, p := range platforms {
		fmt.Fprintf(&b, "%s  kubectl-throttle_%s_%s_%s.tar.gz\n", sum(byte('a'+i)), version, p[0], p[1])
	}
	b.WriteString(sum('f') + "  install.yaml\n")
	return b.String()
}

func TestManifest(t *testing.T) {
	m, err := manifest("v1.2.3", strings.NewReader(allSums("v1.2.3")))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Kind     string
		Metadata struct{ Name string }
		Spec     struct {
			Version          string
			ShortDescription string `json:"shortDescription"`
			Platforms        []struct {
				Selector struct{ MatchLabels map[string]string } `json:"selector"`
				URI      string
				Sha256   string
				Bin      string
				Files    []struct{ From, To string }
			}
		}
	}
	if err := yaml.Unmarshal([]byte(m), &p); err != nil {
		t.Fatalf("not YAML: %v\n%s", err, m)
	}
	if p.Kind != "Plugin" || p.Metadata.Name != "throttle" || p.Spec.Version != "v1.2.3" || len(p.Spec.Platforms) != 5 {
		t.Fatalf("manifest %+v", p)
	}
	if len(p.Spec.ShortDescription) > 50 || strings.HasSuffix(p.Spec.ShortDescription, "?") {
		t.Errorf("shortDescription %q: keep it a short statement, as krew search lists it", p.Spec.ShortDescription)
	}
	w := p.Spec.Platforms[4]
	if w.Selector.MatchLabels["os"] != "windows" || w.Bin != "kubectl-throttle.exe" || w.Sha256 != sum('e') ||
		w.URI != repo+"/releases/download/v1.2.3/kubectl-throttle_v1.2.3_windows_amd64.tar.gz" ||
		w.Files[0].From != "kubectl-throttle_v1.2.3_windows_amd64/kubectl-throttle.exe" || w.Files[1].From != "kubectl-throttle_v1.2.3_windows_amd64/LICENSE" {
		t.Errorf("windows platform %+v", w)
	}
}

func TestManifestRefuses(t *testing.T) {
	for name, c := range map[string]struct{ version, sums string }{
		"not semver":    {"1.2.3", sum('a') + "  kubectl-throttle_1.2.3_linux_amd64.tar.gz\n"},
		"other version": {"v1.2.3", sum('a') + "  kubectl-throttle_v1.2.2_linux_amd64.tar.gz\n"},
		"no archive":    {"v1.2.3", sum('a') + "  install.yaml\n"},
		"bad sum":       {"v1.2.3", "xyz  kubectl-throttle_v1.2.3_linux_amd64.tar.gz\n"},
	} {
		if _, err := manifest(c.version, strings.NewReader(c.sums)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The committed krew-release-bot template is the generator's: regenerate it
// with go run ./hack/krewmanifest -template > .krew.yaml.
func TestCommittedTemplateIsGenerated(t *testing.T) {
	b, err := os.ReadFile("../../.krew.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != template() {
		t.Error(".krew.yaml differs from hack/krewmanifest -template: regenerate it")
	}
}

// The bot's rendering of the committed template is the manifest a release
// attaches, so Krew users of either index get the same plugin. The template
// is rendered as krew-release-bot v0.0.51 renders it (pkg/source/template.go):
// text/template, with addURIAndSha rendering its URL as a template of its own
// and returning "uri: <url>\n    sha256: <sum>".
func TestTemplateRendersTheReleaseManifest(t *testing.T) {
	sums := map[string]string{}
	for i, p := range platforms {
		sums[fmt.Sprintf("%s/releases/download/v1.2.3/kubectl-throttle_v1.2.3_%s_%s.tar.gz", repo, p[0], p[1])] = sum(byte('a' + i))
	}
	funcs := texttemplate.FuncMap{"addURIAndSha": func(url, tag string) string {
		var b strings.Builder
		if err := texttemplate.Must(texttemplate.New("url").Parse(url)).Execute(&b, struct{ TagName string }{tag}); err != nil {
			t.Fatal(err)
		}
		s, ok := sums[b.String()]
		if !ok {
			t.Fatalf("the template asks for %s, which a release has no archive at", b.String())
		}
		return fmt.Sprintf("uri: %s\n    sha256: %s", b.String(), s)
	}}
	tpl, err := texttemplate.New(".krew.yaml").Funcs(funcs).ParseFiles("../../.krew.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var rendered strings.Builder
	if err := tpl.Execute(&rendered, struct{ TagName string }{"v1.2.3"}); err != nil {
		t.Fatal(err)
	}
	m, err := manifest("v1.2.3", strings.NewReader(allSums("v1.2.3")))
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(m, "\n") // past the release manifest's generated-by line
	if rendered.String() != body {
		t.Errorf("the bot renders\n%s\nthe release attaches\n%s", rendered.String(), body)
	}
}

// The template's platforms are the archives make dist builds.
func TestPlatformsMatchTheMakefile(t *testing.T) {
	b, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, p := range platforms {
		want = append(want, p[0]+"/"+p[1])
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "PLATFORMS := "); ok {
			got := strings.Fields(rest)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("Makefile builds %v, the Krew template lists %v", got, want)
			}
			return
		}
	}
	t.Fatal("no PLATFORMS in the Makefile")
}

// krew-index asks for no usage strings in caveats or description: no
// command line of the plugin anywhere in the text.
func TestNoUsageInCaveats(t *testing.T) {
	if strings.Contains(header("v1.0.0"), "kubectl throttle ") {
		t.Error("the manifest carries a command line")
	}
}
