package refs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// The version-pin merge rule: a text conflict in a manifest that is nothing
// but two heads bumping the same version pins is decided for the newer
// versions.
//
// It is a merge rule, not a write door. Every byte it writes comes from the
// three blobs the merge compared: the clean parts as git merged them, and
// each conflicting line as the "ours" line with its version tokens set to
// the newer of the two. A caller only switches the rule on.
//
// It is narrow on purpose. A file is decided only if exactly one format
// reads its path, every conflict pairs ours and theirs line for line, every
// pair is the same once the format's tokens are masked, and every differing
// token pair is one the format can order. Anything else stays a conflict.

// resolvedVersion is one version the rule decided: at line (1-based) of the
// merged path, ours met theirs and chosen was written.
type resolvedVersion struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Ours   string `json:"ours"`
	Theirs string `json:"theirs"`
	Chosen string `json:"chosen"`
}

// token is one version on a line: [start, end) is the span replaced when
// the other side wins, value the dotted number compared, and qualifier the
// suffix both sides must agree on (hasQualifier false for none).
type token struct {
	start, end   int
	text, value  string
	qualifier    string
	hasQualifier bool
}

// pinFormat is one ecosystem's way of spelling a version pin.
type pinFormat struct {
	name      string
	appliesTo func(path string) bool
	tokens    func(line string) []token
}

// pinFormats are every format the rule applies. Add one entry per
// ecosystem. A lockfile never matches.
var pinFormats = []pinFormat{
	{"maven", func(p string) bool { return basename(p) == "pom.xml" }, standalone},
	{"npm", func(p string) bool { return basename(p) == "package.json" }, standalone},
	{"docker", isDockerfile, dockerTokens},
}

// formatFor is the one format that reads path, or nil when none or more
// than one does.
func formatFor(path string) *pinFormat {
	var found *pinFormat
	for i := range pinFormats {
		if pinFormats[i].appliesTo(path) {
			if found != nil {
				return nil
			}
			found = &pinFormats[i]
		}
	}
	return found
}

func basename(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

// versionAt matches a dotted version with an optional -QUALIFIER at the
// start of its input.
var versionAt = regexp.MustCompile(`^(\d+(?:\.\d+)+)(?:-([A-Za-z][A-Za-z0-9]*))?`)

// glued are the characters a standalone version may not touch on either side.
func glued(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-'
}

// standalone is every standalone version on a line: dotted numbers with an
// optional -QUALIFIER, not glued to a letter, digit, '_', '.' or '-'. So
// jdk1.8, foo-1.2.jar and 1.2.3-rc.1 are plain text.
func standalone(line string) []token {
	var tokens []token
	for i := 0; i < len(line); i++ {
		if line[i] < '0' || line[i] > '9' || (i > 0 && glued(line[i-1])) {
			continue
		}
		m := versionAt.FindStringSubmatchIndex(line[i:])
		if m == nil {
			continue
		}
		end := i + m[1]
		if end < len(line) && glued(line[end]) {
			continue
		}
		t := token{start: i, end: end, text: line[i:end], value: line[i+m[2] : i+m[3]]}
		if m[4] >= 0 {
			t.qualifier, t.hasQualifier = line[i+m[4]:i+m[5]], true
		}
		tokens = append(tokens, t)
		i = end - 1
	}
	return tokens
}

func isDockerfile(path string) bool {
	name := basename(path)
	return name == "Dockerfile" ||
		(strings.HasSuffix(name, ".Dockerfile") && len(name) > len(".Dockerfile")) ||
		(strings.HasPrefix(name, "Dockerfile.") && len(name) > len("Dockerfile."))
}

const dockerVersion = `(\d+(?:\.\d+)*)(?:-([A-Za-z0-9][A-Za-z0-9._-]*))?`

// space is Java's \s.
const space = `[ \t\n\x0B\f\r]`

var (
	dockerFrom = regexp.MustCompile(`(?i)^` + space + `*FROM` + space + `+(?:--[a-z-]+=[^ \t\n\x0B\f\r]+` + space + `+)*[^ \t\n\x0B\f\r]+?:(` + dockerVersion + `)(?:` + space + `+AS` + space + `+[^ \t\n\x0B\f\r]+)?` + space + `*$`)
	dockerArg  = regexp.MustCompile(`(?i)^` + space + `*ARG` + space + `+[a-z_][a-z0-9_]*=(` + dockerVersion + `)` + space + `*$`)
)

// dockerTokens reads the tag of a FROM line and the value of a trivial ARG
// NAME=<version>. A line with a digest (@sha256:…) has none.
func dockerTokens(line string) []token {
	if strings.Contains(line, "@") {
		return nil
	}
	for _, re := range []*regexp.Regexp{dockerFrom, dockerArg} {
		m := re.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		t := token{start: m[2], end: m[3], text: line[m[2]:m[3]], value: line[m[4]:m[5]]}
		if m[6] >= 0 {
			t.qualifier, t.hasQualifier = line[m[6]:m[7]], true
		}
		return []token{t}
	}
	return nil
}

// order says which of two differing tokens is newer: positive for ours,
// negative for theirs, 0 when there is no newer side (different
// qualifiers, or one value spelled two ways).
func order(ours, theirs token) int {
	if ours.hasQualifier != theirs.hasQualifier || ours.qualifier != theirs.qualifier {
		return 0
	}
	return compareNumbers(ours.value, theirs.value)
}

// compareNumbers compares dotted numbers component by component as
// numbers of any length, the shorter padded with zeros.
func compareNumbers(left, right string) int {
	a, b := strings.Split(left, "."), strings.Split(right, ".")
	for i := 0; i < max(len(a), len(b)); i++ {
		var x, y string
		if i < len(a) {
			x = strings.TrimLeft(a[i], "0")
		}
		if i < len(b) {
			y = strings.TrimLeft(b[i], "0")
		}
		if len(x) != len(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		if c := strings.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// mask is the line with each token replaced by a NUL.
func mask(line string, tokens []token) string {
	var b strings.Builder
	from := 0
	for _, t := range tokens {
		b.WriteString(line[from:t.start])
		b.WriteByte(0)
		from = t.end
	}
	b.WriteString(line[from:])
	return b.String()
}

// choose decides one conflicting line pair: the ours line with each
// differing token set to the newer one, or ok false when the pair is not a
// pure version bump.
func choose(f *pinFormat, path string, line int, ours, theirs string) (string, []resolvedVersion, bool) {
	if strings.IndexByte(ours, 0) >= 0 || strings.IndexByte(theirs, 0) >= 0 {
		return "", nil, false
	}
	mine, other := f.tokens(ours), f.tokens(theirs)
	if len(mine) != len(other) || mask(ours, mine) != mask(theirs, other) {
		return "", nil, false
	}
	var b strings.Builder
	var found []resolvedVersion
	from := 0
	for i, t := range mine {
		pick := t.text
		if t.text != other[i].text {
			o := order(t, other[i])
			if o == 0 {
				return "", nil, false
			}
			if o < 0 {
				pick = other[i].text
			}
			found = append(found, resolvedVersion{path, line, t.text, other[i].text, pick})
		}
		b.WriteString(ours[from:t.start])
		b.WriteString(pick)
		from = t.end
	}
	b.WriteString(ours[from:])
	return b.String(), found, true
}

// markerSize is the conflict marker length the rule asks git merge-file
// for: long enough that no manifest line is mistaken for one.
const markerSize = 32

// segment is a run of the merged file: clean lines, or one conflict.
type segment struct {
	clean        []string
	ours, theirs []string
	conflict     bool
}

// parseMerged reads git merge-file output into segments, and whether the
// last line ended in a newline.
func parseMerged(out []byte) ([]segment, bool) {
	text := string(out)
	finalNewline := strings.HasSuffix(text, "\n")
	text = strings.TrimSuffix(text, "\n")
	var lines []string
	if text != "" || finalNewline {
		lines = strings.Split(text, "\n")
	}
	marker := func(line string, c byte) bool {
		line = strings.TrimSuffix(line, "\r")
		run := strings.Repeat(string(c), markerSize)
		if c == '=' {
			return line == run
		}
		return line == run || strings.HasPrefix(line, run+" ")
	}
	var segs []segment
	state := 0 // 0 clean, 1 ours, 2 base, 3 theirs
	var cur segment
	for _, line := range lines {
		switch {
		case state == 0 && marker(line, '<'):
			if len(cur.clean) > 0 {
				segs = append(segs, cur)
			}
			cur, state = segment{conflict: true}, 1
		case state == 1 && marker(line, '|'):
			state = 2
		case (state == 1 || state == 2) && marker(line, '='):
			state = 3
		case state == 3 && marker(line, '>'):
			segs = append(segs, cur)
			cur, state = segment{}, 0
		case state == 0:
			cur.clean = append(cur.clean, line)
		case state == 1:
			cur.ours = append(cur.ours, line)
		case state == 3:
			cur.theirs = append(cur.theirs, line)
		}
	}
	if state == 0 && len(cur.clean) > 0 {
		segs = append(segs, cur)
	}
	return segs, finalNewline
}

// decideMerged decides one path from git merge-file's output for it.
// oursMissingNewline and theirsMissingNewline say whether each side's blob
// ends without a newline. ok is false when the rule does not decide it.
func decideMerged(path string, f *pinFormat, merged []byte, oursMissingNewline, theirsMissingNewline bool) ([]byte, []resolvedVersion, bool) {
	segs, finalNewline := parseMerged(merged)
	var out bytes.Buffer
	var versions []resolvedVersion
	written := 0
	conflicts := 0
	for i, seg := range segs {
		if !seg.conflict {
			for _, line := range seg.clean {
				out.WriteString(line + "\n")
				written++
			}
			continue
		}
		conflicts++
		count := len(seg.ours)
		if count == 0 || count != len(seg.theirs) {
			return nil, nil, false
		}
		// Lines compare without their newline, so a conflict at the end of
		// the file where only one side has a final newline would hide that
		// difference; it is one, so refuse it.
		if i == len(segs)-1 && oursMissingNewline != theirsMissingNewline {
			return nil, nil, false
		}
		for k := range count {
			chosen, found, ok := choose(f, path, written+1, seg.ours[k], seg.theirs[k])
			if !ok {
				return nil, nil, false
			}
			out.WriteString(chosen + "\n")
			written++
			versions = append(versions, found...)
		}
	}
	if conflicts == 0 || len(versions) == 0 {
		return nil, nil, false
	}
	content := out.Bytes()
	last := len(segs) - 1
	missing := !finalNewline
	if segs[last].conflict {
		missing = oursMissingNewline
	}
	if missing && len(content) > 0 {
		content = content[:len(content)-1]
	}
	return content, versions, true
}

// decideVersions runs the rule on one text conflict: base (nil for none),
// ours and theirs are the three sides' entries. It returns the decided
// file's content and the versions it chose, or ok false.
func decideVersions(ctx context.Context, o *odb, path string, base, ours, theirs *entry) ([]byte, []resolvedVersion, bool, error) {
	f := formatFor(path)
	if f == nil || !ours.isFile() || !theirs.isFile() || (base != nil && !base.isFile()) {
		return nil, nil, false, nil
	}
	read := func(e *entry) ([]byte, error) {
		if e == nil {
			return nil, nil
		}
		return o.run(ctx, nil, "cat-file", "blob", e.sha)
	}
	sides := make([][]byte, 3)
	for i, e := range []*entry{ours, base, theirs} {
		data, err := read(e)
		if err != nil {
			return nil, nil, false, err
		}
		// A binary file is never a manifest (git's own test: a NUL early on).
		if bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
			return nil, nil, false, nil
		}
		sides[i] = data
	}
	dir, err := os.MkdirTemp("", "qits-merge-file-")
	if err != nil {
		return nil, nil, false, err
	}
	defer os.RemoveAll(dir)
	names := []string{"ours", "base", "theirs"}
	files := make([]string, 3)
	for i, data := range sides {
		files[i] = filepath.Join(dir, names[i])
		if err := os.WriteFile(files[i], data, 0o600); err != nil {
			return nil, nil, false, err
		}
	}
	out, err := o.run(ctx, nil, "-c", "merge.conflictStyle=merge", "merge-file", "-p",
		"--marker-size="+strconv.Itoa(markerSize), "-L", "ours", "-L", "base", "-L", "theirs", files[0], files[1], files[2])
	if err != nil {
		// merge-file exits with the number of conflicts; anything else is
		// a file it would not merge, which is not the rule's.
		if code := gitrepo.ExitCode(err); code < 1 || code > 127 {
			return nil, nil, false, nil
		}
	}
	missing := func(data []byte) bool { return len(data) > 0 && data[len(data)-1] != '\n' }
	content, versions, ok := decideMerged(path, f, out, missing(sides[0]), missing(sides[2]))
	return content, versions, ok, nil
}
