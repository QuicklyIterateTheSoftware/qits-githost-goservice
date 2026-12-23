// Package loc counts the lines of code of a commit, per language, split test
// from main, and keeps the counts in the database. It is the Java githost's
// loc package: the same language table, the same test-path rules and the
// same JSON.
package loc

import (
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
)

// Category says what a language's lines are.
type Category = apigen.Category

// The categories.
var (
	Code = apigen.CategoryCode // code people write
	Data = apigen.CategoryData // data a program reads
	Docs = apigen.CategoryDocs // prose
)

// byBasename names a language by the whole basename, before the first dot,
// so "Dockerfile.builder" is still a Dockerfile. Checked before the
// extension.
var byBasename = map[string]string{
	"dockerfile":    "Dockerfile",
	"containerfile": "Dockerfile",
	"makefile":      "Makefile",
}

var byExtension = map[string]string{
	"java":       "Java",
	"kt":         "Kotlin",
	"kts":        "Kotlin",
	"ts":         "TypeScript",
	"tsx":        "TypeScript",
	"js":         "JavaScript",
	"jsx":        "JavaScript",
	"mjs":        "JavaScript",
	"cjs":        "JavaScript",
	"html":       "HTML",
	"css":        "CSS",
	"scss":       "CSS",
	"sql":        "SQL",
	"xml":        "XML",
	"xsd":        "XML",
	"json":       "JSON",
	"yaml":       "YAML",
	"yml":        "YAML",
	"md":         "Markdown",
	"sh":         "Shell",
	"bash":       "Shell",
	"properties": "Properties",
	"py":         "Python",
	"go":         "Go",
	"toml":       "TOML",
	"gradle":     "Gradle",
}

// lockfiles carry a language's extension but a package manager writes them.
// They are skipped like a path with no language.
var lockfiles = map[string]bool{
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"pnpm-lock.yaml":      true,
	"yarn.lock":           true,
	"bun.lock":            true,
	"deno.lock":           true,
}

var categories = map[string]Category{
	"Java":       Code,
	"Kotlin":     Code,
	"TypeScript": Code,
	"JavaScript": Code,
	"HTML":       Code,
	"CSS":        Code,
	"SQL":        Code,
	"Shell":      Code,
	"Python":     Code,
	"Go":         Code,
	"Gradle":     Code,
	"Dockerfile": Code,
	"Makefile":   Code,
	"XML":        Data,
	"JSON":       Data,
	"YAML":       Data,
	"Properties": Data,
	"TOML":       Data,
	"Markdown":   Docs,
}

// LanguageOf names the language of a slash-separated tree path. ok is false
// for a path the table does not name: such a path is not counted at all,
// never put in an "Other" bucket.
func LanguageOf(path string) (string, bool) {
	base := strings.ToLower(path[strings.LastIndexByte(path, '/')+1:])
	if lockfiles[base] {
		return "", false
	}
	bare, _, _ := strings.Cut(base, ".")
	if name, ok := byBasename[bare]; ok {
		return name, true
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot == len(base)-1 {
		return "", false // no extension, a dotfile, or a trailing dot
	}
	name, ok := byExtension[base[dot+1:]]
	return name, ok
}

// CategoryOf is the category of a language LanguageOf names. It panics for
// any other name: the table is closed, and a test checks it is whole.
func CategoryOf(language string) Category {
	c, ok := categories[language]
	if !ok {
		panic("loc: no category for language " + language)
	}
	return c
}

// testSegments put everything below them in the test column.
// golden-masters and pacts hold recorded answers and consumer contracts;
// testdata holds Go test fixtures.
var testSegments = map[string]bool{
	"test": true, "tests": true, "spec": true, "specs": true,
	"__tests__": true, "golden-masters": true, "pacts": true,
	"testdata": true,
}

var (
	specSuffix = regexp.MustCompile(`^.*\.(spec|test)\.(ts|tsx|js)$`)
	// jvmSuffix is case-sensitive: lower-cased, *IT.java would claim every
	// edit.java.
	jvmSuffix = regexp.MustCompile(`^.*(Tests?|IT)\.(java|kt)$`)
)

// IsTest reports whether a repository-relative path is test code. Anything
// the rules do not claim is main code. A directory spelled like a spec file
// (a screenshot harness writes one) claims everything below it.
func IsTest(path string) bool {
	slash := strings.LastIndexByte(path, '/')
	if slash >= 0 {
		for _, seg := range strings.Split(strings.ToLower(path[:slash]), "/") {
			if testSegments[seg] || specSuffix.MatchString(seg) {
				return true
			}
		}
	}
	base := path[slash+1:]
	lower := strings.ToLower(base)
	return specSuffix.MatchString(lower) || jvmSuffix.MatchString(base) ||
		strings.HasSuffix(lower, "_test.go")
}
