package loc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// MaxCountedBlobBytes is the largest blob the scan counts. A text file past
// it is generated content that would swamp the numbers.
const MaxCountedBlobBytes = 2 * 1024 * 1024

// LanguageLoc is one language's line counts at one commit.
type LanguageLoc struct {
	Language  string   `json:"language"`
	Category  Category `json:"category"`
	MainLines int64    `json:"mainLines"`
	TestLines int64    `json:"testLines"`
}

// Summary is a commit's whole count: the answer of the per-repository /loc
// and the stored payload, byte for byte. It carries no rev: it is a pure
// function of the commit, so every spelling of the commit shares one row.
type Summary struct {
	CommitSHA string        `json:"commitSha"`
	Languages []LanguageLoc `json:"languages"`
}

// Scan counts the lines of commit, sorted largest total first, ties by name.
//
// It counts a regular or executable blob whose path has a language, of at
// most MaxCountedBlobBytes, that is not binary. It skips symlinks, gitlinks,
// lockfiles and every path the commit's own .gitattributes mark
// linguist-generated or linguist-vendored.
func Scan(ctx context.Context, repo *gitrepo.Repo, commit string) ([]LanguageLoc, error) {
	entries, err := repo.List(ctx, commit, true)
	if err != nil {
		return nil, err
	}
	type candidate struct{ path, language string }
	var wanted []candidate
	var shas []string
	hasAttributes := false
	for _, e := range entries {
		if e.Type != "blob" {
			continue
		}
		if e.Name() == ".gitattributes" {
			hasAttributes = true
		}
		if !e.IsFile() || e.Size > MaxCountedBlobBytes {
			continue
		}
		language, ok := LanguageOf(e.Path)
		if !ok {
			continue
		}
		wanted = append(wanted, candidate{e.Path, language})
		shas = append(shas, e.SHA)
	}
	if hasAttributes && len(wanted) > 0 {
		paths := make([]string, len(wanted))
		for i, c := range wanted {
			paths[i] = c.path
		}
		skip, err := notWrittenByHand(ctx, repo, commit, paths)
		if err != nil {
			return nil, err
		}
		var keptWanted []candidate
		var keptSHAs []string
		for i, c := range wanted {
			if !skip[c.path] {
				keptWanted = append(keptWanted, c)
				keptSHAs = append(keptSHAs, shas[i])
			}
		}
		wanted, shas = keptWanted, keptSHAs
	}

	counts := map[string]*[2]int64{} // main, test
	i := 0
	err = repo.EachBlob(ctx, shas, func(_ string, data []byte) error {
		c := wanted[i]
		i++
		if IsBinary(data, true) {
			return nil
		}
		n := counts[c.language]
		if n == nil {
			n = &[2]int64{}
			counts[c.language] = n
		}
		column := 0
		if IsTest(c.path) {
			column = 1
		}
		n[column] += Lines(data)
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]LanguageLoc, 0, len(counts))
	for language, n := range counts {
		out = append(out, LanguageLoc{Language: language, Category: CategoryOf(language), MainLines: n[0], TestLines: n[1]})
	}
	slices.SortFunc(out, func(a, b LanguageLoc) int {
		ta, tb := a.MainLines+a.TestLines, b.MainLines+b.TestLines
		if ta != tb {
			if ta > tb {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Language, b.Language)
	})
	return out, nil
}

// notWrittenByHand returns the paths the commit's .gitattributes mark
// linguist-generated or linguist-vendored. A bare repository has no work
// tree, and `check-attr --source` needs git 2.40, so the commit's tree is
// read into a scratch index and check-attr reads the attributes from there.
func notWrittenByHand(ctx context.Context, repo *gitrepo.Repo, commit string, paths []string) (map[string]bool, error) {
	dir, err := os.MkdirTemp("", "qits-loc-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := repo.RunEnv(ctx, env, nil, "read-tree", commit); err != nil {
		return nil, err
	}
	var in bytes.Buffer
	for _, p := range paths {
		in.WriteString(p)
		in.WriteByte(0)
	}
	out, err := repo.RunEnv(ctx, env, &in, "check-attr", "--cached", "--stdin", "-z", "linguist-generated", "linguist-vendored")
	if err != nil {
		return nil, err
	}
	// -z answers "<path>\0<attribute>\0<info>\0" per path and attribute.
	fields := bytes.Split(out, []byte{0})
	skip := map[string]bool{}
	for i := 0; i+2 < len(fields); i += 3 {
		info := string(fields[i+2])
		if info == "set" || strings.EqualFold(info, "true") {
			skip[string(fields[i])] = true
		}
	}
	return skip, nil
}

// binaryWindow is how far IsBinary looks: JGit's RawText buffer size.
const binaryWindow = 8 * 1024

// IsBinary is JGit's RawText.isBinary, which the Java githost answers with:
// a NUL byte, or a CR not followed by LF, in the first 8 KiB. complete says
// data is the whole blob; then a trailing CR also counts.
func IsBinary(raw []byte, complete bool) bool {
	length := len(raw)
	if length > binaryWindow {
		length = binaryWindow
		complete = false
	}
	ptr := -1
	for ptr < length-2 {
		ptr++
		current := raw[ptr]
		if current == 0 {
			return true
		}
		if current == '\r' {
			ptr++
			if raw[ptr] != '\n' {
				return true
			}
		}
	}
	if ptr == length-2 {
		ptr++
		current := raw[ptr]
		return current == 0 || (current == '\r' && complete)
	}
	return false
}

// Lines counts lines as JGit's RawText does: every LF ends one, and text
// after the last LF is one more.
func Lines(data []byte) int64 {
	n := int64(bytes.Count(data, []byte{'\n'}))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n
}
