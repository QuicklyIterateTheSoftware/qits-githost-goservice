package wrapper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// ConfigPath is a repository's own configuration.
const ConfigPath = ".config/qits/repository.yml"

// ErrConfig is a repository configuration that does not parse or states a
// value no row may take.
var ErrConfig = errors.New("wrapper: the repository configuration is not valid")

// Config is what a repository states about itself in ConfigPath. Found is
// false when the branch or the file is not there; then nothing is stated.
// Any legacy repository.archived key in the file is ignored.
type Config struct {
	Found bool
	// Archetype is repository.archetype, upper-cased with - read as _, as
	// qits-projects' QitsConfigParser reads it; nil when not stated.
	Archetype *string
}

// ReadConfig reads ConfigPath at branch. A file that does not parse, or
// that states an unknown archetype, PROJECT or AGENT_CONFIG, is ErrConfig.
func ReadConfig(ctx context.Context, repo *gitrepo.Repo, branch string) (Config, error) {
	tip, err := Tip(ctx, repo, branch)
	if err != nil || tip == "" {
		return Config{}, err
	}
	raw, ok, err := ReadFile(ctx, repo, tip, ConfigPath)
	if err != nil || !ok {
		return Config{}, err
	}
	var doc struct {
		Repository struct {
			Archetype *string `yaml:"archetype"`
		} `yaml:"repository"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Config{}, fmt.Errorf("%w: %s does not parse: %v", ErrConfig, ConfigPath, err)
	}
	out := Config{Found: true}
	if a := doc.Repository.Archetype; a != nil {
		name := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(*a)), "-", "_")
		switch {
		case !repositories.ValidArchetype(name):
			return Config{}, fmt.Errorf("%w: repository.archetype %q is none of %s", ErrConfig, *a, strings.Join(repositories.Archetypes, ", "))
		case name == apigen.RepositoryArchetypeProject.String():
			return Config{}, fmt.Errorf("%w: repository.archetype PROJECT is the project's wrapper's alone", ErrConfig)
		case name == apigen.RepositoryArchetypeAgentConfig.String():
			return Config{}, fmt.Errorf("%w: repository.archetype AGENT_CONFIG is that of a retired kind of repository, which no repository takes any more", ErrConfig)
		}
		out.Archetype = &name
	}
	return out, nil
}
