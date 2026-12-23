package wrapper

import (
	"embed"
	"io/fs"
	"strings"
)

// The templates are qits-projects' template resources, carried over
// verbatim: the first commit of a blank component (repository), of a
// project's wrapper (project) and of a project's qits-agent-config
// (agent-config). The project's release.yml, release-steps.yml and
// maintenance.yml are this host's own (qits-5048, qits-5053). As there, a path segment dot-<x> is committed as .<x>,
// and a file <name>.symlink as a symlink <name> to its trimmed content.
//
//go:embed template/repository template/project template/agent-config
var templateFS embed.FS

// The templates by name.
const (
	RepositoryTemplate  = "repository"
	ProjectTemplate     = "project"
	AgentConfigTemplate = "agent-config"
)

// The template commits' messages, as qits-projects writes them.
const (
	SeedMessage            = "chore(platform): initialize the repository template skeleton"
	ProjectSeedMessage     = "chore(platform): initialize the project template skeleton"
	AgentConfigSeedMessage = "chore(platform): initialize the agent configuration template skeleton"
)

const symlinkSuffix = ".symlink"

// Tree is what a seed commit holds: regular files (path -> content) and
// symlinks (path -> target).
type Tree struct {
	Files map[string][]byte
	Links map[string]string
}

// Template returns the template of that name; an unknown name is empty.
func Template(name string) Tree {
	root := "template/" + name
	out := Tree{Files: map[string][]byte{}, Links: map[string]string{}}
	// The embedded tree is fixed at build time and the walk only reads it,
	// so it cannot fail; an unknown root walks nothing.
	_ = fs.WalkDir(templateFS, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, _ := templateFS.ReadFile(path)
		segs := strings.Split(strings.TrimPrefix(path, root+"/"), "/")
		for i, s := range segs {
			if rest, ok := strings.CutPrefix(s, "dot-"); ok {
				segs[i] = "." + rest
			}
		}
		p := strings.Join(segs, "/")
		if link, ok := strings.CutSuffix(p, symlinkSuffix); ok {
			out.Links[link] = strings.TrimSpace(string(raw))
			return nil
		}
		out.Files[p] = raw
		return nil
	})
	return out
}
