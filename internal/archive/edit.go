// Package archive asks for a repository to be archived or unarchived
// (qits-3386; qits-projects' RepositoryArchive and RepositoryArchivedEdit,
// qits-1784): repository.archived in its .config/qits/repository.yml,
// edited as text on a branch of its own and released through the
// repository's release request, never pushed to main.
package archive

import (
	"errors"
	"reflect"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// Path is the file the edit writes.
const Path = wrapper.ConfigPath

// RefusedCode is the error code of an edit refused as unsafe.
const RefusedCode = "ARCHIVE_EDIT_REFUSED"

// created is the file an archive writes where there was none.
const created = "# This repository's qits configuration. `repository.archived` was written by the" +
	" platform's archive action (qits-1784).\n" +
	"version: 1\n" +
	"repository:\n" +
	"  archived: true\n"

var (
	section       = regexp.MustCompile(`^repository:[ \t]*(#.*)?$`)
	sectionInline = regexp.MustCompile(`^repository:[ \t]*[^ \t#].*$`)
	archivedLine  = regexp.MustCompile(`^([ \t]+archived[ \t]*:)([ \t]*)([^#]*?)([ \t]+#.*)?$`)
)

// Refused is an edit that cannot be made safely; nothing was written.
type Refused struct{ Why string }

func (e *Refused) Error() string {
	return Path + " cannot be edited safely: " + e.Why + ". Nothing was written; edit the file by hand."
}

func refused(why string) error { return &Refused{why} }

// Edit is the file after the edit; Changed is false when it already says
// what was asked.
type Edit struct {
	Changed bool
	Content string
}

// Apply edits content (found false: there is no file) to say
// repository.archived: true (archive) or not to say it. The text is edited,
// comments and every other key kept, and the result must parse to the same
// document but for repository.archived, else the edit is *Refused.
func Apply(content string, found, archive bool) (Edit, error) {
	if !found {
		if archive {
			return Edit{Changed: true, Content: created}, nil
		}
		return Edit{}, nil
	}
	before, err := parse(content, "the file")
	if err != nil {
		return Edit{}, err
	}
	repo, err := repositoryOf(before)
	if err != nil {
		return Edit{}, err
	}
	if archive == (archivedValue(repo) == true) {
		return Edit{Content: content}, nil
	}
	var edited string
	if archive {
		edited, err = archiveText(content)
	} else {
		edited, err = unarchiveText(content)
	}
	if err == nil {
		err = verify(before, edited, archive)
	}
	if err != nil {
		return Edit{}, err
	}
	return Edit{Changed: true, Content: edited}, nil
}

func archiveText(content string) (string, error) {
	lines := splitLines(content)
	sec, err := sectionLine(lines)
	if err != nil {
		return "", err
	}
	if sec < 0 {
		return content + "\nrepository:\n  archived: true\n", nil
	}
	end := sectionEnd(lines, sec)
	indent, ok := childIndent(lines, sec, end)
	if at := findArchived(lines, sec, end, indent, ok); at >= 0 {
		m := archivedLine.FindStringSubmatch(strip(lines[at]))
		lines[at] = m[1] + " true" + m[4] + newlineOf(lines[at])
		return strings.Join(lines, ""), nil
	}
	newline := newlineOf(lines[sec])
	if newline == "" {
		lines[sec] += "\n"
		newline = "\n"
	}
	if !ok {
		indent = "  "
	}
	lines = append(lines[:sec+1], append([]string{indent + "archived: true" + newline}, lines[sec+1:]...)...)
	return strings.Join(lines, ""), nil
}

func unarchiveText(content string) (string, error) {
	lines := splitLines(content)
	sec, err := sectionLine(lines)
	if err != nil {
		return "", err
	}
	if sec < 0 {
		return "", refused("there is no block-style `repository:` section to remove `archived` from")
	}
	end := sectionEnd(lines, sec)
	indent, ok := childIndent(lines, sec, end)
	at := findArchived(lines, sec, end, indent, ok)
	if at < 0 {
		return "", refused("`repository.archived` is not a line of the `repository:` section")
	}
	return strings.Join(append(lines[:at], lines[at+1:]...), ""), nil
}

func childIndent(lines []string, sec, end int) (string, bool) {
	for i := sec + 1; i < end; i++ {
		if body := strip(lines[i]); !blankOrComment(body) {
			return leadingWhitespace(body), true
		}
	}
	return "", false
}

func findArchived(lines []string, sec, end int, indent string, ok bool) int {
	if !ok {
		return -1
	}
	for i := sec + 1; i < end; i++ {
		body := strip(lines[i])
		if archivedLine.MatchString(body) && leadingWhitespace(body) == indent {
			return i
		}
	}
	return -1
}

func sectionLine(lines []string) (int, error) {
	found := -1
	for i, l := range lines {
		line := strip(l)
		switch {
		case section.MatchString(line):
			if found >= 0 {
				return -1, refused("`repository:` appears more than once")
			}
			found = i
		case sectionInline.MatchString(line):
			return -1, refused("`repository:` is not a block-style mapping (a flow-style `{…}` or a scalar), which" +
				" this action does not rewrite")
		}
	}
	return found, nil
}

func sectionEnd(lines []string, sec int) int {
	for i := sec + 1; i < len(lines); i++ {
		line := strip(lines[i])
		if !blankOrComment(line) && line[0] != ' ' && line[0] != '\t' {
			return i
		}
	}
	return len(lines)
}

// splitLines splits content after each "\n", keeping it.
func splitLines(content string) []string {
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func newlineOf(line string) string {
	switch {
	case strings.HasSuffix(line, "\r\n"):
		return "\r\n"
	case strings.HasSuffix(line, "\n"):
		return "\n"
	}
	return ""
}

func strip(line string) string { return strings.TrimSuffix(line, newlineOf(line)) }

func blankOrComment(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.HasPrefix(t, "#")
}

func leadingWhitespace(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}

func verify(before map[string]any, edited string, archive bool) error {
	after, err := parse(edited, "the edited file")
	if err != nil {
		return err
	}
	repo, err := repositoryOf(after)
	if err != nil {
		return err
	}
	v := archivedValue(repo)
	if archive && v != true || !archive && v != nil {
		return refused("the edited file does not say `repository.archived` as asked")
	}
	if !reflect.DeepEqual(withoutArchived(before), withoutArchived(after)) {
		return refused("the edit would change more than `repository.archived`")
	}
	return nil
}

func withoutArchived(doc map[string]any) map[string]any {
	out := make(map[string]any, len(doc))
	for k, v := range doc {
		out[k] = v
	}
	repo, present := out["repository"]
	switch r := repo.(type) {
	case map[string]any:
		rest := make(map[string]any, len(r))
		for k, v := range r {
			if k != "archived" {
				rest[k] = v
			}
		}
		if len(rest) == 0 {
			delete(out, "repository")
		} else {
			out["repository"] = rest
		}
	default:
		if present && repo == nil {
			delete(out, "repository")
		}
	}
	return out
}

func parse(content, what string) (map[string]any, error) {
	var root any
	if err := yaml.Unmarshal([]byte(content), &root); err != nil {
		return nil, refused(what + " is not valid YAML: " + firstLine(err.Error()))
	}
	if root == nil {
		return map[string]any{}, nil
	}
	m, ok := root.(map[string]any)
	if !ok {
		return nil, refused(what + " is not a YAML mapping")
	}
	return m, nil
}

func repositoryOf(doc map[string]any) (map[string]any, error) {
	repo := doc["repository"]
	if repo == nil {
		return nil, nil
	}
	m, ok := repo.(map[string]any)
	if !ok {
		return nil, refused("`repository` is not a mapping")
	}
	return m, nil
}

func archivedValue(repo map[string]any) any {
	if repo == nil {
		return nil
	}
	return repo["archived"]
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// IsRefused reports an unsafe edit.
func IsRefused(err error) bool {
	var r *Refused
	return errors.As(err, &r)
}
