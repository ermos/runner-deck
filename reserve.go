package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	// pcLabel distingue les runners de cette machine des runners externes.
	pcLabel = "runner-deck"
	// variableName est lue par les workflows :
	//   runs-on: ${{ vars.RUNNER_DECK || 'self-hosted' }}
	variableName = "RUNNER_DECK"
)

var errNoWorkflow = errors.New("aucun workflow n'utilise la variable : remplace « runs-on: self-hosted » par « runs-on: ${{ vars." +
	variableName + " || 'self-hosted' }} » sur la branche par défaut")

// reservation : les jobs d'une cible sont envoyés au PC tant que runner-deck tourne.
type reservation struct {
	Repos  []string `json:"repos"`  // dépôts qui portent la variable
	Active bool     `json:"active"` // la variable est (peut-être) posée
	Error  string   `json:"-"`
}

// reserver pose et retire la variable. L'état est enregistré avant chaque
// changement : après un plantage, le lancement suivant sait quoi nettoyer.
type reserver struct {
	gh     *gitHub
	docker containers
	path   string

	op sync.Mutex // une seule opération à la fois
	mu sync.Mutex // protège items
	// items contient toutes les réservations demandées, actives ou non.
	items map[string]reservation
}

func newReserver(gh *gitHub, d containers, path string) *reserver {
	v := &reserver{gh: gh, docker: d, path: path, items: map[string]reservation{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &v.items)
	}
	return v
}

func statePath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "runner-deck", "state.json")
}

func (v *reserver) all() map[string]reservation {
	v.mu.Lock()
	defer v.mu.Unlock()
	return maps.Clone(v.items)
}

// put enregistre une réservation, ou l'efface si r est nil.
func (v *reserver) put(target string, r *reservation) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if r == nil {
		delete(v.items, target)
	} else {
		v.items[target] = *r
	}
	b, err := json.MarshalIndent(v.items, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.path), 0o700); err != nil {
		return err
	}
	tmp := v.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, v.path)
}

// set active ou désactive la réservation d'une cible à la demande de l'utilisateur.
func (v *reserver) set(ctx context.Context, target string, on bool) error {
	v.op.Lock()
	defer v.op.Unlock()
	if !on {
		if err := v.release(ctx, target); err != nil {
			return err
		}
		return v.put(target, nil)
	}
	if _, exists := v.all()[target]; exists {
		return nil
	}
	ready, err := v.ready(ctx, target)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("lance d'abord un runner de ce PC pour cette cible, sinon les jobs resteraient bloqués")
	}
	if err := v.activate(ctx, target); err != nil {
		if !v.all()[target].Active {
			_ = v.put(target, nil)
		}
		return err
	}
	return nil
}

// ready indique si un runner de ce PC peut prendre les jobs de la cible, et lui
// ajoute le label au besoin (runners créés avant cette fonction).
func (v *reserver) ready(ctx context.Context, target string) (bool, error) {
	cs, err := v.docker.list(ctx)
	if err != nil {
		return false, nil // Docker arrêté : aucun runner local ne tourne
	}
	local := map[string]bool{}
	for _, c := range cs {
		if c.Target == target && c.State == "running" {
			local[c.Name] = true
		}
	}
	if len(local) == 0 {
		return false, nil
	}
	list, err := v.gh.runners(ctx, target)
	if err != nil {
		return false, err
	}
	ready := false
	for _, r := range list {
		if !local[r.Name] || r.Status != "online" {
			continue
		}
		if !r.hasLabel(pcLabel) {
			if err := v.gh.addLabel(ctx, target, r.ID, pcLabel); err != nil {
				return false, err
			}
		}
		ready = true
	}
	return ready, nil
}

func (v *reserver) activate(ctx context.Context, target string) error {
	repos, err := v.gh.reposUsingVariable(ctx, target)
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return errNoWorkflow
	}
	if err := v.put(target, &reservation{Repos: repos, Active: true}); err != nil {
		return err
	}
	for _, repo := range repos {
		if err := v.gh.setVariable(ctx, repo, variableName, pcLabel); err != nil {
			return errors.Join(err, v.release(ctx, target))
		}
	}
	return nil
}

// release retire la variable partout. En cas d'échec la réservation reste
// marquée active, pour être réessayée.
func (v *reserver) release(ctx context.Context, target string) error {
	r, ok := v.all()[target]
	if !ok || !r.Active {
		return nil
	}
	var errs error
	for _, repo := range r.Repos {
		errs = errors.Join(errs, v.gh.deleteVariable(ctx, repo, variableName))
	}
	if errs != nil {
		return errs
	}
	r.Active, r.Error = false, ""
	return v.put(target, &r)
}

// tick aligne la variable sur la réalité : posée seulement si un runner du PC est prêt.
func (v *reserver) tick(ctx context.Context) {
	v.op.Lock()
	defer v.op.Unlock()
	for target, r := range v.all() {
		ready, err := v.ready(ctx, target)
		if err == nil && ready != r.Active {
			if ready {
				err = v.activate(ctx, target)
			} else {
				err = v.release(ctx, target)
			}
		}
		v.mu.Lock()
		cur := v.items[target]
		cur.Error = ""
		if err != nil {
			cur.Error = err.Error()
		}
		v.items[target] = cur
		v.mu.Unlock()
	}
}

// run surveille les réservations jusqu'à l'annulation de ctx, puis les libère.
// Elles restent enregistrées et reprennent au lancement suivant.
func (v *reserver) run(ctx context.Context) {
	for ctx.Err() == nil {
		v.tick(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Second):
		}
	}
	end, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v.op.Lock()
	defer v.op.Unlock()
	for target := range v.all() {
		_ = v.release(end, target)
	}
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
