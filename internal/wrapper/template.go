package wrapper

import (
	"embed"
	"io/fs"
	"strings"
)

// The repository template is qits-projects' repository-template resources,
// carried over verbatim: a blank component's first commit. A path segment
// dot-<x> is committed as .<x>, as there.
//
//go:embed template/repository
var templateFS embed.FS

const templateRoot = "template/repository"

// SeedMessage is the template commit's message, as qits-projects writes it.
const SeedMessage = "chore(platform): initialize the repository template skeleton"

// Template returns the repository template: path -> content.
func Template() map[string][]byte {
	out := map[string][]byte{}
	// The embedded tree is fixed at build time and the walk only reads it,
	// so it cannot fail.
	_ = fs.WalkDir(templateFS, templateRoot, func(path string, d fs.DirEntry, _ error) error {
		if d.IsDir() {
			return nil
		}
		raw, _ := templateFS.ReadFile(path)
		segs := strings.Split(strings.TrimPrefix(path, templateRoot+"/"), "/")
		for i, s := range segs {
			if rest, ok := strings.CutPrefix(s, "dot-"); ok {
				segs[i] = "." + rest
			}
		}
		out[strings.Join(segs, "/")] = raw
		return nil
	})
	return out
}
