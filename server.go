package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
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
}

func newServer(host, token string, gh *gitHub, d containers) *server {
	s := &server{host: host, token: token, gh: gh, docker: d, mux: http.NewServeMux(), activity: newActivity(time.Now())}
	s.mux.HandleFunc("GET /{$}", s.index)
	s.mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "runner-deck") })
	s.mux.HandleFunc("GET /api/alive", s.api(s.alive))
	s.mux.HandleFunc("GET /api/targets", s.api(s.targets))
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

func (s *server) list(r *http.Request) (any, error) {
	cs, err := s.docker.list(r.Context())
	if err != nil {
		return nil, err
	}
	// Un seul appel GitHub par cible, en parallèle.
	byTarget := map[string]map[string]ghRunner{}
	for _, c := range cs {
		byTarget[c.Target] = nil
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		warning string
		names   []string
	)
	for t := range byTarget {
		names = append(names, t)
	}
	for _, t := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := s.gh.runners(r.Context(), t)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				warning = t + " : " + err.Error()
				return
			}
			m := map[string]ghRunner{}
			for _, x := range list {
				m[x.Name] = x
			}
			byTarget[t] = m
		}()
	}
	wg.Wait()

	out := make([]Runner, 0, len(cs))
	for _, c := range cs {
		status := "unknown"
		if m := byTarget[c.Target]; m != nil {
			x, ok := m[c.Name]
			switch {
			case !ok:
				status = "absent"
			case x.Busy:
				status = "busy"
			default:
				status = x.Status
			}
		}
		out = append(out, Runner{c.Name, c.Target, c.Labels, c.State, c.Detail, status})
	}
	return map[string]any{"runners": out, "warning": warning}, nil
}

type createRequest struct {
	Target string `json:"target"`
	Name   string `json:"name"`
	Labels string `json:"labels"`
	Count  int    `json:"count"`
}

func (c *createRequest) validate() error {
	c.Labels = strings.ReplaceAll(c.Labels, " ", "")
	parts := strings.Split(c.Target, "/")
	if len(parts) > 2 {
		return errors.New("cible invalide")
	}
	for _, p := range parts {
		if !segmentRe.MatchString(p) || p == "." || p == ".." {
			return errors.New("cible invalide : attendu « organisation » ou « propriétaire/dépôt »")
		}
	}
	if !nameRe.MatchString(c.Name) {
		return errors.New("nom invalide : lettres, chiffres, tirets, 50 caractères maximum")
	}
	if c.Labels != "" && !labelsRe.MatchString(c.Labels) {
		return errors.New("labels invalides : sépare-les par des virgules")
	}
	if c.Count < 1 || c.Count > maxPerCreate {
		return fmt.Errorf("le nombre de runners doit être entre 1 et %d", maxPerCreate)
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
		if err := s.docker.run(ctx, runnerSpec{name, req.Target, req.Labels, tok}); err != nil {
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
