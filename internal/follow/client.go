package follow

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Project is a project as qits-projects lists it.
type Project struct {
	ID   string
	Slug string
}

// Entry is one repository of a project's list (listProjectRepositories):
// the row, and whether the project's wrapper declares it.
type Entry struct {
	Repository Repository `json:"repository"`
	Declared   bool       `json:"declared"`
}

// Repository is qits-projects' RepositoryDto, the fields the follow copies.
type Repository struct {
	ID         string      `json:"id"`
	Name       *string     `json:"name"`
	BackupURL  *string     `json:"backupUrl"`
	MainBranch *string     `json:"mainBranch"`
	Archetype  *string     `json:"archetype"`
	Component  *string     `json:"component"`
	ProjectID  string      `json:"projectId"`
	Archived   bool        `json:"archived"`
	LastBackup *LastBackup `json:"lastBackup"`
}

// LastBackup is how the last backup went.
type LastBackup struct {
	Outcome string     `json:"outcome"`
	At      *time.Time `json:"at"`
	Detail  *string    `json:"detail"`
}

// Source is where the rows come from. *ProjectsClient is one; the tests
// fake it.
type Source interface {
	// Projects lists every project.
	Projects(ctx context.Context) ([]Project, error)
	// Repositories lists a project's repositories.
	Repositories(ctx context.Context, projectID string) ([]Entry, error)
}

// ProjectsClient reads qits-projects' APIs:
//
//	GET /projects/api/projects                          listProjects
//	GET /projects/api/projects/{projectId}/repositories listProjectRepositories
type ProjectsClient struct {
	// URL is qits-projects' origin.
	URL string
	// HTTP sends the requests with the service's qits:system bearer
	// (httpx.NewClient with the service's tokens).
	HTTP *http.Client
}

// maxAnswer bounds an answer: a project's list of a few hundred rows is far
// below it.
const maxAnswer = 16 << 20

// Projects lists every project.
func (c *ProjectsClient) Projects(ctx context.Context) ([]Project, error) {
	var out struct {
		Entries []struct {
			Project *struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			} `json:"project"`
		} `json:"entries"`
	}
	if err := c.get(ctx, "/projects/api/projects", &out); err != nil {
		return nil, err
	}
	list := make([]Project, 0, len(out.Entries))
	for _, e := range out.Entries {
		if e.Project == nil || e.Project.ID == "" || e.Project.Slug == "" {
			return nil, fmt.Errorf("qits-projects listed a project with no id or slug")
		}
		list = append(list, Project{ID: e.Project.ID, Slug: e.Project.Slug})
	}
	return list, nil
}

// Repositories lists a project's repositories.
func (c *ProjectsClient) Repositories(ctx context.Context, projectID string) ([]Entry, error) {
	var out struct {
		Entries *[]Entry `json:"entries"`
	}
	if err := c.get(ctx, "/projects/api/projects/"+url.PathEscape(projectID)+"/repositories", &out); err != nil {
		return nil, err
	}
	if out.Entries == nil {
		return nil, fmt.Errorf("qits-projects' answer for project %s has no entries", projectID)
	}
	return *out.Entries, nil
}

// get reads path's JSON answer into v. Anything but 200 is an error.
func (c *ProjectsClient) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("qits-projects could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	switch {
	case err != nil:
		return fmt.Errorf("qits-projects' answer could not be read: %w", err)
	case len(raw) > maxAnswer:
		return fmt.Errorf("qits-projects' answer to %s is larger than %d bytes", path, maxAnswer)
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("qits-projects answered %d to %s", res.StatusCode, path)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("qits-projects' answer to %s is not the expected JSON: %w", path, err)
	}
	return nil
}
