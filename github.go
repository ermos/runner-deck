package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Target struct {
	Name   string `json:"name"` // "org" ou "owner/repo"
	Kind   string `json:"kind"` // "org" ou "repo"
	Public bool   `json:"public"`
}

type ghRunner struct {
	ID     int64     `json:"id"`
	Name   string    `json:"name"`
	Status string    `json:"status"`
	Busy   bool      `json:"busy"`
	Labels []ghLabel `json:"labels"`
}

type ghLabel struct {
	Name string `json:"name"`
	Type string `json:"type"` // « read-only » ou « custom »
}

// gitHub parle à l'API avec le jeton de GitHub CLI : rien n'est stocké ici.
type gitHub struct {
	base  string
	http  *http.Client
	token func(context.Context) (string, error)
}

func newGitHub() *gitHub {
	return &gitHub{
		base:  "https://api.github.com",
		http:  &http.Client{Timeout: 30 * time.Second},
		token: cached(ghToken, time.Minute),
	}
}

func ghToken(ctx context.Context) (string, error) {
	bin, err := exec.LookPath("gh")
	if err != nil {
		// Le PATH peut être périmé juste après l'installation.
		bin = filepath.Join(os.Getenv("ProgramFiles"), "GitHub CLI", "gh.exe")
		if _, err := os.Stat(bin); err != nil {
			return "", errors.New("GitHub CLI (gh) est introuvable")
		}
	}
	out, err := command(ctx, bin, "auth", "token", "--hostname", "github.com").Output()
	tok := strings.TrimSpace(string(out))
	if err != nil || tok == "" {
		return "", errors.New("non connecté à GitHub : lance « gh auth login -s admin:org »")
	}
	return tok, nil
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	msg := fmt.Sprintf("GitHub a répondu %d : %s", e.Status, e.Message)
	if e.Status == http.StatusForbidden || e.Status == http.StatusNotFound {
		msg += " (droits insuffisants ? Pour une organisation : gh auth refresh -s admin:org)"
	}
	return msg
}

func (g *gitHub) call(ctx context.Context, method, path string, out any) error {
	return g.send(ctx, method, path, nil, out)
}

func (g *gitHub) send(ctx context.Context, method, path string, body io.Reader, out any) error {
	tok, err := g.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "runner-deck")
	res, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var body struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&body)
		return &apiError{res.StatusCode, body.Message}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// runnersPath donne le chemin d'API des runners d'une cible déjà validée.
func runnersPath(target string) string {
	if strings.Contains(target, "/") {
		return "/repos/" + target + "/actions/runners"
	}
	return "/orgs/" + target + "/actions/runners"
}

// targets liste les organisations et dépôts dont l'utilisateur est admin.
func (g *gitHub) targets(ctx context.Context) ([]Target, error) {
	list := []Target{}
	for page := 1; ; page++ {
		var orgs []struct {
			Role         string `json:"role"`
			Organization struct {
				Login string `json:"login"`
			} `json:"organization"`
		}
		if err := g.call(ctx, "GET", fmt.Sprintf("/user/memberships/orgs?state=active&per_page=100&page=%d", page), &orgs); err != nil {
			return nil, err
		}
		for _, o := range orgs {
			if o.Role == "admin" {
				list = append(list, Target{Name: o.Organization.Login, Kind: "org"})
			}
		}
		if len(orgs) < 100 {
			break
		}
	}
	for page := 1; ; page++ {
		var repos []struct {
			FullName    string `json:"full_name"`
			Private     bool   `json:"private"`
			Archived    bool   `json:"archived"`
			Permissions struct {
				Admin bool `json:"admin"`
			} `json:"permissions"`
		}
		if err := g.call(ctx, "GET", fmt.Sprintf("/user/repos?sort=pushed&per_page=100&page=%d", page), &repos); err != nil {
			return nil, err
		}
		for _, r := range repos {
			if r.Permissions.Admin && !r.Archived {
				list = append(list, Target{Name: r.FullName, Kind: "repo", Public: !r.Private})
			}
		}
		if len(repos) < 100 {
			break
		}
	}
	return list, nil
}

func (g *gitHub) registrationToken(ctx context.Context, target string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := g.call(ctx, "POST", runnersPath(target)+"/registration-token", &out)
	return out.Token, err
}

func (g *gitHub) runners(ctx context.Context, target string) ([]ghRunner, error) {
	var all []ghRunner
	for page := 1; ; page++ {
		var out struct {
			Runners []ghRunner `json:"runners"`
		}
		if err := g.call(ctx, "GET", fmt.Sprintf("%s?per_page=100&page=%d", runnersPath(target), page), &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runners...)
		if len(out.Runners) < 100 {
			return all, nil
		}
	}
}

// unregister retire le runner de GitHub ; un runner déjà absent n'est pas une erreur.
func (g *gitHub) unregister(ctx context.Context, target, name string) error {
	list, err := g.runners(ctx, target)
	if err != nil {
		return err
	}
	for _, r := range list {
		if r.Name != name {
			continue
		}
		if r.Busy {
			return errors.New("ce runner exécute un job, attends la fin avant de le supprimer")
		}
		err := g.call(ctx, "DELETE", fmt.Sprintf("%s/%d", runnersPath(target), r.ID), nil)
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}
