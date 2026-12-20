package dispatch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/project"
)

// RecipeProposal is chief's suggested environment for a repo, awaiting
// user approval before it is written to .chief/project.yaml.
type RecipeProposal struct {
	Recipe    project.CloudRecipe `json:"recipe"`
	RepoURL   string              `json:"repo_url,omitempty"`
	Rationale string              `json:"rationale,omitempty"`
	// Devcontainer is true when the proposal started from a detected
	// devcontainer.json.
	Devcontainer bool     `json:"devcontainer,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	// Resolved is false when cloud_stack's resolver rejected the recipe;
	// Warnings then carries the reason.
	Resolved bool `json:"resolved"`
	// Available lists what the endpoint offers, for the confirm UI.
	AvailableBases   []string `json:"available_bases,omitempty"`
	AvailablePacks   []string `json:"available_packs,omitempty"`
	AvailableBundles []string `json:"available_bundles,omitempty"`
}

var githubRE = regexp.MustCompile(`github\.com[:/]+([^/]+)/([^/.]+?)(?:\.git)?/?$`)

// GitHubSlug turns a GitHub URL (https or ssh) into "owner/name".
func GitHubSlug(repoURL string) string {
	m := githubRE.FindStringSubmatch(strings.TrimSpace(repoURL))
	if m == nil {
		return ""
	}
	return m[1] + "/" + m[2]
}

// ProposeRecipe builds an environment proposal for a repo:
//  1. ask cloud_stack to translate a devcontainer.json if the repo has one;
//  2. ask claude -p (when available) to pick base + packs from what the
//     endpoint offers, given the repo's top-level files;
//  3. validate the result with POST /v1/recipes:resolve.
func ProposeRecipe(ctx context.Context, client *cloudstack.Client, claude JSONRunner, repoDir, repoURL, branch string) (RecipeProposal, error) {
	p := RecipeProposal{RepoURL: repoURL}
	bases, err := client.ListBases(ctx)
	if err != nil {
		return p, fmt.Errorf("list base images: %w", err)
	}
	packs, _ := client.ListPacks(ctx)
	bundles, _ := client.ListBundles(ctx)
	p.AvailableBases = itemNames(bases)
	p.AvailablePacks = itemNames(packs)
	p.AvailableBundles = itemNames(bundles)

	if slug := GitHubSlug(repoURL); slug != "" {
		if det, err := client.DetectDevcontainer(ctx, slug, branch); err == nil && det.Detected && det.Manifest != nil {
			p.Devcontainer = true
			p.Recipe.Base = det.Manifest.Spec.Environment.Base
			p.Recipe.Packs = append(p.Recipe.Packs, det.Manifest.Spec.Environment.Capabilities...)
			p.Warnings = append(p.Warnings, det.Warnings...)
			p.Rationale = "translated from the repo's devcontainer.json"
		} else if err != nil {
			p.Warnings = append(p.Warnings, "devcontainer detection: "+err.Error())
		}
	}

	if claude != nil {
		var raw struct {
			Base      string   `json:"base"`
			Packs     []string `json:"packs"`
			Bundle    string   `json:"bundle"`
			Rationale string   `json:"rationale"`
		}
		if err := claude.RunJSON(ctx, buildRecipePrompt(repoDir, repoURL, p), &raw); err == nil {
			if raw.Base != "" && contains(p.AvailableBases, raw.Base) {
				p.Recipe.Base = raw.Base
			}
			for _, pk := range raw.Packs {
				if contains(p.AvailablePacks, pk) {
					p.Recipe.Packs = appendUnique(p.Recipe.Packs, pk)
				}
			}
			if raw.Bundle != "" && contains(p.AvailableBundles, raw.Bundle) {
				p.Recipe.Bundle = raw.Bundle
			}
			if raw.Rationale != "" {
				p.Rationale = strings.TrimSpace(strings.TrimSpace(p.Rationale+"; ") + " " + raw.Rationale)
			}
		} else {
			p.Warnings = append(p.Warnings, "claude proposal unavailable: "+err.Error())
		}
	}
	if p.Recipe.Base == "" && len(p.AvailableBases) > 0 {
		p.Recipe.Base = p.AvailableBases[0]
	}
	// Claude Code + git are needed for every chief dispatch.
	for _, must := range []string{"claude-code", "git-tools"} {
		if contains(p.AvailablePacks, must) {
			p.Recipe.Packs = appendUnique(p.Recipe.Packs, must)
		}
	}
	sort.Strings(p.Recipe.Packs)

	caps := append([]string(nil), p.Recipe.Packs...)
	if p.Recipe.Bundle != "" {
		caps = append(caps, p.Recipe.Bundle)
	}
	_, err = client.ResolveRecipe(ctx, cloudstack.Manifest{
		APIVersion: cloudstack.ManifestAPIVersion, Kind: cloudstack.ManifestKind,
		Metadata: cloudstack.ManifestMeta{Name: "chief-setup-probe"},
		Spec: cloudstack.ManifestSpec{
			Repositories: []cloudstack.ManifestRepository{{URL: repoURL, Ref: nz(branch, "main")}},
			Environment:  cloudstack.ManifestEnvironment{Base: p.Recipe.Base, Capabilities: caps},
		},
	})
	if err != nil {
		p.Warnings = append(p.Warnings, "recipe does not resolve: "+err.Error())
	} else {
		p.Resolved = true
	}
	return p, nil
}

func buildRecipePrompt(repoDir, repoURL string, p RecipeProposal) string {
	var b strings.Builder
	b.WriteString("Pick a cloud development environment for this repository.\n\n")
	fmt.Fprintf(&b, "repo: %s\n", repoURL)
	if files := topLevelFiles(repoDir, 60); len(files) > 0 {
		fmt.Fprintf(&b, "top-level files: %s\n", strings.Join(files, ", "))
	}
	if p.Devcontainer {
		fmt.Fprintf(&b, "devcontainer.json suggests: base=%s packs=[%s]\n", p.Recipe.Base, strings.Join(p.Recipe.Packs, ", "))
	}
	fmt.Fprintf(&b, "\navailable base images: %s\n", strings.Join(p.AvailableBases, ", "))
	fmt.Fprintf(&b, "available capability packs: %s\n", strings.Join(p.AvailablePacks, ", "))
	fmt.Fprintf(&b, "available bundles (presets of packs): %s\n", strings.Join(p.AvailableBundles, ", "))
	b.WriteString("\nThe environment must let Claude Code build, test and open a PR for this repo. Choose only from the lists above.\n")
	b.WriteString(`Reply with ONLY JSON: {"base": "<base>", "packs": ["<pack>"], "bundle": "<bundle or empty>", "rationale": "<one sentence>"}`)
	return b.String()
}

func topLevelFiles(dir string, limit int) []string {
	if dir == "" {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") && n != ".devcontainer" && n != ".github" && n != ".tool-versions" && n != ".nvmrc" {
			continue
		}
		if e.IsDir() {
			n += "/"
		}
		out = append(out, n)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// LocalRepoURL reads `origin` from a repo's .git/config without shelling
// out. Returns "" when unknown.
func LocalRepoURL(repoDir string) string {
	b, err := os.ReadFile(filepath.Join(repoDir, ".git", "config"))
	if err != nil {
		return ""
	}
	inOrigin := false
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "[") {
			inOrigin = ln == `[remote "origin"]`
			continue
		}
		if inOrigin && strings.HasPrefix(ln, "url") {
			if i := strings.Index(ln, "="); i >= 0 {
				u := strings.TrimSpace(ln[i+1:])
				// Normalise git@github.com:o/r.git to https for cloning
				// with the host GitHub token.
				if slug := GitHubSlug(u); slug != "" {
					return "https://github.com/" + slug
				}
				return u
			}
		}
	}
	return ""
}

func itemNames(items []cloudstack.CatalogItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it.Metadata.Name != "" {
			out = append(out, it.Metadata.Name)
		}
	}
	sort.Strings(out)
	return out
}
