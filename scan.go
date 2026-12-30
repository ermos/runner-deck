package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const maxParallel = 16

// each exécute fn sur chaque élément, avec un parallélisme limité, et renvoie
// la première erreur.
func each[T any](items []T, fn func(T) error) error {
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
		slots = make(chan struct{}, maxParallel)
	)
	for _, it := range items {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			if err := fn(it); err != nil {
				once.Do(func() { first = err })
			}
		}()
	}
	wg.Wait()
	return first
}

// cached évite de relancer « gh auth token » à chacun des appels d'un scan.
func cached(fetch func(context.Context) (string, error), ttl time.Duration) func(context.Context) (string, error) {
	var (
		mu    sync.Mutex
		value string
		until time.Time
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().Before(until) {
			return value, nil
		}
		v, err := fetch(ctx)
		if err == nil {
			value, until = v, time.Now().Add(ttl)
		}
		return v, err
	}
}

func (r ghRunner) hasLabel(name string) bool {
	return slices.ContainsFunc(r.Labels, func(l ghLabel) bool { return strings.EqualFold(l.Name, name) })
}

func isStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == status
}

func jsonBody(v any) *bytes.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

func (g *gitHub) addLabel(ctx context.Context, target string, id int64, label string) error {
	return g.send(ctx, "POST", fmt.Sprintf("%s/%d/labels", runnersPath(target), id), jsonBody(map[string][]string{"labels": {label}}), nil)
}

func (g *gitHub) setVariable(ctx context.Context, repo, name, value string) error {
	body := map[string]string{"name": name, "value": value}
	err := g.send(ctx, "POST", "/repos/"+repo+"/actions/variables", jsonBody(body), nil)
	if isStatus(err, http.StatusConflict) { // existe déjà
		err = g.send(ctx, "PATCH", "/repos/"+repo+"/actions/variables/"+name, jsonBody(body), nil)
	}
	return err
}

func (g *gitHub) deleteVariable(ctx context.Context, repo, name string) error {
	err := g.call(ctx, "DELETE", "/repos/"+repo+"/actions/variables/"+name, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// reposUsingVariable cherche les dépôts de la cible dont un workflow de la
// branche par défaut lit la variable RUNNER_DECK.
func (g *gitHub) reposUsingVariable(ctx context.Context, target string) ([]string, error) {
	repos := []string{target}
	if !strings.Contains(target, "/") {
		repos = nil
		for page := 1; ; page++ {
			var list []struct {
				FullName string `json:"full_name"`
				Archived bool   `json:"archived"`
			}
			if err := g.call(ctx, "GET", fmt.Sprintf("/orgs/%s/repos?per_page=100&page=%d", target, page), &list); err != nil {
				return nil, err
			}
			for _, r := range list {
				if !r.Archived {
					repos = append(repos, r.FullName)
				}
			}
			if len(list) < 100 {
				break
			}
		}
	}
	var (
		mu    sync.Mutex
		found []string
	)
	err := each(repos, func(repo string) error {
		uses, err := g.usesVariable(ctx, repo)
		if uses {
			mu.Lock()
			defer mu.Unlock()
			found = append(found, repo)
		}
		return err
	})
	slices.Sort(found)
	return found, err
}

func (g *gitHub) usesVariable(ctx context.Context, repo string) (bool, error) {
	const dir = "/contents/.github/workflows"
	var files []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if err := g.call(ctx, "GET", "/repos/"+repo+dir, &files); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return false, nil // pas de workflow
		}
		return false, err
	}
	for _, f := range files {
		if f.Type != "file" || !segmentRe.MatchString(f.Name) || !(strings.HasSuffix(f.Name, ".yml") || strings.HasSuffix(f.Name, ".yaml")) {
			continue
		}
		var file struct {
			Content []byte `json:"content"` // base64, décodé par encoding/json
		}
		if err := g.call(ctx, "GET", "/repos/"+repo+dir+"/"+f.Name, &file); err != nil {
			return false, err
		}
		if bytes.Contains(file.Content, []byte("vars."+variableName)) {
			return true, nil
		}
	}
	return false, nil
}

// scan relève les runners de toutes les cibles ; celles sans runner sont omises.
func (g *gitHub) scan(ctx context.Context) (map[string][]ghRunner, error) {
	targets, err := g.targets(ctx)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	found := map[string][]ghRunner{}
	err = each(targets, func(t Target) error {
		list, err := g.runners(ctx, t.Name)
		if isStatus(err, http.StatusForbidden) || isStatus(err, http.StatusNotFound) {
			return nil // Actions désactivé ou droits insuffisants : rien à montrer
		}
		if len(list) > 0 {
			mu.Lock()
			defer mu.Unlock()
			found[t.Name] = list
		}
		return err
	})
	return found, err
}
