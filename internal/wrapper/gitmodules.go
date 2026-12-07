// Package wrapper is a project's wrapper repository as this host reads and
// writes it (qits-3385, epic qits-3368): the catalog its .gitmodules
// declares, the commits that add, rename or remove an entry, the template a
// new repository is seeded with, and a repository's own
// .config/qits/repository.yml. It ports qits-projects' WrapperGitmodules,
// WrapperPath, WrapperSubmoduleWriter and ProjectTemplate.
//
// Everything here works on the bare repository with git plumbing, with no
// working tree. The database is the caller's.
package wrapper

import (
	"errors"
	"fmt"
	"strings"
)

// GitmodulesPath is the file the catalog is.
const GitmodulesPath = ".gitmodules"

// Entry is one [submodule "<name>"] section.
type Entry struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

// ErrMalformed is a .gitmodules this host does not read: a section header
// that does not close, a submodule section without a quoted name, a key
// outside a section, or one name in two sections.
var ErrMalformed = errors.New("wrapper: the .gitmodules is malformed")

// ErrNameTaken is a name the wrapper already declares at another path or url.
var ErrNameTaken = errors.New("wrapper: the wrapper already declares that name")

// ErrPathTaken is a path another entry of the wrapper already mounts.
var ErrPathTaken = errors.New("wrapper: another entry already mounts that path")

// section is one section's line span [start, end), its name ("" for a
// section that is not a submodule) and its keys, the last value winning.
type section struct {
	start, end int
	name       string
	submodule  bool
	keys       map[string]string
}

func malformed(line int, why string) error {
	return fmt.Errorf("%w: line %d %s", ErrMalformed, line+1, why)
}

// parse reads the sections of content.
func parse(content string) ([]section, []string, error) {
	lines := strings.Split(content, "\n")
	var out []section
	names := map[string]bool{}
	current := -1
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			if current >= 0 {
				out[current].end = i
			}
			if !strings.HasSuffix(line, "]") {
				return nil, nil, malformed(i, "opens a section that does not close")
			}
			inner := strings.TrimSpace(line[1 : len(line)-1])
			s := section{start: i, end: len(lines), keys: map[string]string{}}
			if strings.HasPrefix(strings.ToLower(inner), "submodule") {
				s.submodule = true
				name, ok := quoted(strings.TrimSpace(inner[len("submodule"):]))
				if !ok {
					return nil, nil, malformed(i, `is a submodule section without a quoted name`)
				}
				if names[name] {
					return nil, nil, malformed(i, "declares the submodule "+name+" a second time")
				}
				names[name] = true
				s.name = name
			}
			out = append(out, s)
			current = len(out) - 1
			continue
		}
		if current < 0 {
			return nil, nil, malformed(i, "holds a key outside any section")
		}
		key, value, _ := strings.Cut(line, "=")
		out[current].keys[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return out, lines, nil
}

// quoted reads `"name"`: a non-empty name with no quote or backslash in it.
func quoted(s string) (string, bool) {
	if len(s) < 3 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", false
	}
	name := s[1 : len(s)-1]
	if strings.ContainsAny(name, "\"\\") || strings.TrimSpace(name) == "" {
		return "", false
	}
	return name, true
}

// Parse returns every submodule section in file order. A section without a
// path still appears: the caller decides what an incomplete entry means.
func Parse(content string) ([]Entry, error) {
	sections, _, err := parse(content)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for _, s := range sections {
		if s.submodule {
			out = append(out, Entry{Name: s.name, Path: s.keys["path"], URL: s.keys["url"], Branch: s.keys["branch"]})
		}
	}
	return out, nil
}

// render is the one entry shape this host writes (CLAUDE.md, "Submodules").
func render(name, path string) []string {
	return []string{
		`[submodule "` + name + `"]`,
		"\tpath = " + path,
		"\turl = ../" + name + ".git",
		"\tbranch = main",
		"\tignore = all",
		"\tupdate = merge",
	}
}

// Add returns content with an entry for name mounted under dir
// (components/<component>): every other byte stays where it was. An entry
// already declaring exactly this name, path and url leaves the content as it
// is. The name at another path or url is ErrNameTaken; the path under
// another name is ErrPathTaken.
func Add(content, name, dir string) (string, error) {
	sections, _, err := parse(content)
	if err != nil {
		return "", err
	}
	path, url := dir+"/"+name, "../"+name+".git"
	for _, s := range sections {
		if !s.submodule {
			continue
		}
		same := s.name == name
		if same && s.keys["path"] == path && s.keys["url"] == url {
			return content, nil
		}
		if same {
			return "", fmt.Errorf("%w: %s is at %s", ErrNameTaken, name, s.keys["path"])
		}
		if s.keys["path"] == path {
			return "", fmt.Errorf("%w: %s mounts %s", ErrPathTaken, s.name, path)
		}
	}
	out := content
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out + strings.Join(render(name, path), "\n") + "\n", nil
}

// Find returns the entry name declares, if any.
func Find(content, name string) (Entry, bool, error) {
	entries, err := Parse(content)
	if err != nil {
		return Entry{}, false, err
	}
	for _, e := range entries {
		if e.Name == name {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// Remove returns content without the section name; every other section
// keeps its bytes. No such section leaves the content as it is.
func Remove(content, name string) (string, error) {
	return splice(content, name, nil)
}

// Rename returns content with the section name replaced, at its place, by
// the entry shape for newName mounted under dir ("" for the top level). No such section leaves the
// content as it is. newName or its path in another section is ErrNameTaken
// or ErrPathTaken.
func Rename(content, name, newName, dir string) (string, error) {
	sections, _, err := parse(content)
	if err != nil {
		return "", err
	}
	path := Join(dir, newName)
	for _, s := range sections {
		if !s.submodule || s.name == name {
			continue
		}
		if s.name == newName {
			return "", fmt.Errorf("%w: %s is at %s", ErrNameTaken, newName, s.keys["path"])
		}
		if s.keys["path"] == path {
			return "", fmt.Errorf("%w: %s mounts %s", ErrPathTaken, s.name, path)
		}
	}
	return splice(content, name, render(newName, path))
}

// splice replaces the lines of section name with with (nil removes them).
func splice(content, name string, with []string) (string, error) {
	sections, lines, err := parse(content)
	if err != nil {
		return "", err
	}
	for _, s := range sections {
		if !s.submodule || s.name != name {
			continue
		}
		end := s.end
		// A section's span runs to the next header; keep the blank and
		// comment lines at its end, which belong to what follows.
		for end > s.start+1 && isTrivia(lines[end-1]) {
			end--
		}
		out := append(append(append([]string{}, lines[:s.start]...), with...), lines[end:]...)
		return strings.Join(out, "\n"), nil
	}
	return content, nil
}

func isTrivia(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || t[0] == '#' || t[0] == ';'
}
