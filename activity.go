package main

import (
	"sync"
	"time"
)

const (
	openGrace  = 60 * time.Second // temps laissé à la fenêtre pour s'ouvrir
	closeGrace = 10 * time.Second // tolère un rechargement de la page
)

// activity compte les requêtes en cours. Chaque fenêtre ouverte en garde une en
// permanence (/api/alive) : on ne peut pas se fier au processus du navigateur,
// Edge se relance lui-même et rend la main aussitôt.
type activity struct {
	mu       sync.Mutex
	active   int
	deadline time.Time
}

func newActivity(now time.Time) *activity { return &activity{deadline: now.Add(openGrace)} }

func (a *activity) begin() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active++
}

func (a *activity) end(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active--
	a.deadline = now.Add(closeGrace)
}

func (a *activity) done(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active == 0 && now.After(a.deadline)
}

// wait bloque jusqu'à ce que toutes les fenêtres soient fermées.
func (a *activity) wait() {
	for !a.done(time.Now()) {
		time.Sleep(time.Second)
	}
}
