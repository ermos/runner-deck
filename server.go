package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML string

const maxPerCreate = 10

var (
	segmentRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,49}$`)
	labelsRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,50}(,[A-Za-z0-9_.-]{1,50}){0,19}$`)
)

type Runner struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	Labels string `json:"labels"`
	State  string `json:"state"`  // état du conteneur
	Detail string `json:"detail"` // « Up 3 minutes »
	GitHub string `json:"github"` // online, offline, busy, absent ou unknown
}

type server struct {
	host, token string
	gh          *gitHub
	docker      containers
	mux         *http.ServeMux
	activity    *activity
	reserve     *reserver

	cacheMu sync.Mutex
	cache   map[string][]ghRunner // derniers runners vus sur GitHub, par cible
}

func newServer(host, token string, gh *gitHub, d containers, state string) *server {
	s := &server{host: host, token: token, gh: gh, docker: d, mux: http.NewServeMux(), activity: newActivity(time.Now()),
		reserve: newReserver(gh, d, state), cache: map[string][]ghRunner{}}
	s.mux.HandleFunc("GET /{$}", s.index)
	s.mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "runner-deck") })
	s.mux.HandleFunc("GET /api/alive", s.api(s.alive))
	s.mux.HandleFunc("GET /api/targets", s.api(s.targets))
	s.mux.HandleFunc("POST /api/scan", s.api(s.scan))
	s.mux.HandleFunc("POST /api/reserve", s.api(s.setReserve))
	s.mux.HandleFunc("GET /api/runners", s.api(s.list))
	s.mux.HandleFunc("POST /api/runners", s.api(s.create))
	s.mux.HandleFunc("POST /api/runners/{name}/{action}", s.api(s.action))
	s.mux.HandleFunc("GET /api/runners/{name}/logs", s.api(s.logs))
	return s
}

// ServeHTTP refuse tout autre Host pour bloquer le DNS rebinding.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != s.host {
		http.Error(w, "hôte refusé", http.StatusForbidden)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *server) index(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	fmt.Fprint(w, strings.Replace(indexHTML, "{{TOKEN}}", s.token, 1))
}

// api exige le jeton de session : un autre site web ne peut pas piloter l'outil.
func (s *server) api(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Token")), []byte(s.token)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":"session expirée, relance runner-deck"}`)
			return
		}
		s.activity.begin()
		defer func() { s.activity.end(time.Now()) }()
		out, err := fn(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			out = map[string]string{"error": err.Error()}
		}
		_ = json.NewEncoder(w).Encode(out)
	}
}

// alive reste en attente tant que la fenêtre est ouverte.
func (s *server) alive(r *http.Request) (any, error) {
	<-r.Context().Done()
	return nil, nil
}

func (s *server) targets(r *http.Request) (any, error) { return s.gh.targets(r.Context()) }

// group rassemble les runners d'un dépôt ou d'une organisation.
type group struct {
	Target   string      `json:"target"`
	Local    []Runner    `json:"local"`
	External []Runner    `json:"external"`
	Reserved bool        `json:"reserved"` // « PC seulement » demandé
	Reserve  reservation `json:"reserve"`
	Error    string      `json:"error"`
}

func githubStatus(r ghRunner) string {
	if r.Busy {
		return "busy"
	}
	return r.Status
}

func (s *server) list(r *http.Request) (any, error) {
	cs, dockerErr := s.docker.list(r.Context())
	reserved := s.reserve.all()

	groups := map[string]*group{}
	add := func(t string) *group {
		if groups[t] == nil {
			groups[t] = &group{Target: t, Local: []Runner{}, External: []Runner{}}
		}
		return groups[t]
	}
	for _, c := range cs {
		add(c.Target)
	}
	for t, x := range reserved {
		g := add(t)
		g.Reserved, g.Reserve, g.Error = true, x, x.Error
	}

	// Les cibles utilisées par ce PC sont relues à chaque fois, les autres
	// viennent du dernier scan : cela ménage le quota de l'API.
	live := sortedKeys(groups)
	var mu sync.Mutex
	_ = each(live, func(t string) error {
		list, err := s.gh.runners(r.Context(), t)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			groups[t].Error = err.Error()
			return nil
		}
		s.remember(t, list)
		return nil
	})
	known := s.known()
	for t, list := range known {
		if len(list) > 0 {
			add(t)
		}
	}

	local := map[string]bool{}
	for _, c := range cs {
		local[c.Target+"\t"+c.Name] = true
		g, status := groups[c.Target], "unknown"
		if list, ok := known[c.Target]; ok && g.Error == "" {
			status = "absent"
			for _, x := range list {
				if x.Name == c.Name {
					status = githubStatus(x)
				}
			}
		}
		g.Local = append(g.Local, Runner{c.Name, c.Target, c.Labels, c.State, c.Detail, status})
	}
	out := []*group{}
	for _, t := range sortedKeys(groups) {
		g := groups[t]
		for _, x := range known[t] {
			if local[t+"\t"+x.Name] {
				continue
			}
			var labels []string
			for _, l := range x.Labels {
				if l.Type != "read-only" {
					labels = append(labels, l.Name)
				}
			}
			g.External = append(g.External, Runner{Name: x.Name, Target: t, Labels: strings.Join(labels, ","), GitHub: githubStatus(x)})
		}
		out = append(out, g)
	}
	warning := ""
	if dockerErr != nil {
		warning = dockerErr.Error()
	}
	return map[string]any{"groups": out, "warning": warning}, nil
}

func (s *server) remember(target string, list []ghRunner) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.cache[target] = list
}

func (s *server) known() map[string][]ghRunner {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return maps.Clone(s.cache)
}

// scan cherche les runners de toutes les cibles, y compris hors de ce PC.
func (s *server) scan(r *http.Request) (any, error) {
	found, err := s.gh.scan(r.Context())
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.cache = found
	return map[string]int{"targets": len(found)}, nil
}

func (s *server) setReserve(r *http.Request) (any, error) {
	var req struct {
		Target string `json:"target"`
		On     bool   `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(&req); err != nil {
		return nil, errors.New("requête invalide")
	}
	if err := validTarget(req.Target); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, s.reserve.set(context.WithoutCancel(r.Context()), req.Target, req.On)
}

func validTarget(target string) error {
	parts := strings.Split(target, "/")
	for _, p := range parts {
		if len(parts) > 2 || !segmentRe.MatchString(p) || p == "." || p == ".." {
			return errors.New("cible invalide : attendu « organisation » ou « propriétaire/dépôt »")
		}
	}
	return nil
}

type createRequest struct {
	Target string `json:"target"`
	Name   string `json:"name"`
	Labels string `json:"labels"`
	Count  int    `json:"count"`
	// Memory est la RAM maximale de chaque runner, jobs Docker compris, en Go.
	Memory float64 `json:"memory"`
}

func (c *createRequest) validate() error {
	c.Labels = strings.ReplaceAll(c.Labels, " ", "")
	if err := validTarget(c.Target); err != nil {
		return err
	}
	if !nameRe.MatchString(c.Name) {
		return errors.New("nom invalide : lettres, chiffres, tirets, 50 caractères maximum")
	}
	if c.Labels != "" && !labelsRe.MatchString(c.Labels) {
		return errors.New("labels invalides : sépare-les par des virgules")
	}
	if c.Memory < 1 || c.Memory > 64 {
		return errors.New("la RAM par runner doit être entre 1 et 64 Go")
	}
	if c.Count < 1 || c.Count > maxPerCreate {
		return fmt.Errorf("le nombre de runners doit être entre 1 et %d", maxPerCreate)
	}
	return nil
}

// checkMemory refuse de promettre plus de RAM que Docker n'en a : au-delà, un
// pic de plusieurs jobs fige tout le moteur.
func (s *server) checkMemory(ctx context.Context, wanted int) error {
	total, err := s.docker.memory(ctx)
	if err != nil {
		return err
	}
	cs, err := s.docker.list(ctx)
	if err != nil {
		return err
	}
	used := 0
	for _, c := range cs {
		used += c.Memory
	}
	if used+wanted > total {
		gb := func(m int) float64 { return float64(m) / 1024 }
		return fmt.Errorf("pas assez de RAM : Docker a %.1f Go, %.1f déjà réservés, %.1f demandés. Baisse la RAM ou le nombre, ou augmente la mémoire dans Docker Desktop > Settings > Resources",
			gb(total), gb(used), gb(wanted))
	}
	return nil
}

func (s *server) create(r *http.Request) (any, error) {
	var req createRequest
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(&req); err != nil {
		return nil, errors.New("requête invalide")
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	// Fermer la fenêtre ne doit pas laisser une création à moitié faite.
	ctx := context.WithoutCancel(r.Context())
	mem := int(req.Memory * 1024)
	if err := s.checkMemory(ctx, mem*req.Count); err != nil {
		return nil, err
	}
	if err := s.docker.ensureImage(ctx); err != nil {
		return nil, err
	}
	tok, err := s.gh.registrationToken(ctx, req.Target)
	if err != nil {
		return nil, err
	}
	created := []string{}
	for range req.Count {
		name := req.Name + "-" + randomHex(3)
		if err := s.docker.run(ctx, runnerSpec{name, req.Target, req.Labels, tok, mem}); err != nil {
			return nil, fmt.Errorf("%d runner(s) créé(s) sur %d : %w", len(created), req.Count, err)
		}
		created = append(created, name)
	}
	return map[string]any{"created": created}, nil
}

// find garantit qu'on ne touche qu'aux conteneurs créés par runner-deck.
func (s *server) find(r *http.Request) (container, error) {
	cs, err := s.docker.list(r.Context())
	if err != nil {
		return container{}, err
	}
	for _, c := range cs {
		if c.Name == r.PathValue("name") {
			return c, nil
		}
	}
	return container{}, errors.New("runner inconnu")
}

func (s *server) action(r *http.Request) (any, error) {
	c, err := s.find(r)
	if err != nil {
		return nil, err
	}
	ctx, action := context.WithoutCancel(r.Context()), r.PathValue("action")
	if action == "remove" {
		if err := s.gh.unregister(ctx, c.Target, c.Name); err != nil {
			return nil, err
		}
	}
	return map[string]bool{"ok": true}, s.docker.do(ctx, action, c.Name)
}

func (s *server) logs(r *http.Request) (any, error) {
	c, err := s.find(r)
	if err != nil {
		return nil, err
	}
	out, err := s.docker.logs(r.Context(), c.Name)
	return map[string]string{"logs": out}, err
}
