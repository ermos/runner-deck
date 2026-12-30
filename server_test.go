package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeDocker struct {
	items []container
	specs []runnerSpec
	calls []string
}

func (f *fakeDocker) list(context.Context) ([]container, error) { return f.items, nil }
func (f *fakeDocker) ensureImage(context.Context) error         { return nil }
func (f *fakeDocker) memory(context.Context) (int, error)       { return 8192, nil }
func (f *fakeDocker) run(_ context.Context, s runnerSpec) error {
	f.specs = append(f.specs, s)
	return nil
}
func (f *fakeDocker) do(_ context.Context, action, name string) error {
	f.calls = append(f.calls, action+" "+name)
	return nil
}
func (f *fakeDocker) logs(context.Context, string) (string, error) { return "log", nil }

// setup simule GitHub avec deux runners : « a » libre (id 1) et « b » occupé (id 2).
func setup(t *testing.T) (*server, *fakeDocker, *[]string) {
	t.Helper()
	var hits []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/registration-token"):
			w.Write([]byte(`{"token":"REG"}`))
		default:
			w.Write([]byte(`{"runners":[{"id":1,"name":"a","status":"online"},{"id":2,"name":"b","status":"online","busy":true}]}`))
		}
	}))
	t.Cleanup(api.Close)
	gh := &gitHub{base: api.URL, http: api.Client(), token: func(context.Context) (string, error) { return "x", nil }}
	d := &fakeDocker{items: []container{{Name: "a", State: "running", Target: "me/repo"}, {Name: "b", State: "running", Target: "me/repo"}}}
	return newServer("local", "secret", gh, d, filepath.Join(t.TempDir(), "state.json")), d, &hits
}

func do(s *server, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "local"
	r.Header.Set("X-Token", token)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestRejectsForeignRequests(t *testing.T) {
	s, d, _ := setup(t)
	if w := do(s, "POST", "/api/runners/a/remove", "{}", "wrong"); w.Code != http.StatusForbidden {
		t.Errorf("mauvais jeton accepté : %d", w.Code)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "evil.example"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "secret") {
		t.Errorf("hôte étranger accepté : %d", w.Code)
	}
	if len(d.calls) != 0 {
		t.Errorf("actions exécutées : %v", d.calls)
	}
}

func TestCreate(t *testing.T) {
	s, d, hits := setup(t)
	w := do(s, "POST", "/api/runners", `{"target":"my-org","name":"ci","labels":"x, y","count":2,"memory":3.5}`, "secret")
	if w.Code != 200 || len(d.specs) != 2 {
		t.Fatalf("code %d, specs %v : %s", w.Code, d.specs, w.Body)
	}
	if got := d.specs[0]; got.Token != "REG" || got.Memory != 3584 || got.Labels != "x,y" || got.Name == d.specs[1].Name {
		t.Errorf("spec inattendue : %+v", got)
	}
	if (*hits)[0] != "POST /orgs/my-org/actions/runners/registration-token" {
		t.Errorf("appel inattendu : %v", *hits)
	}
}

func TestCreateRefusesMoreMemoryThanDocker(t *testing.T) {
	s, d, hits := setup(t)
	d.items[0].Memory = 4096 // sur 8192
	w := do(s, "POST", "/api/runners", `{"target":"me/repo","name":"ci","count":2,"memory":2.5}`, "secret")
	if w.Code != 400 || len(d.specs) != 0 || len(*hits) != 0 {
		t.Errorf("accepté à tort : code %d, %v, %v", w.Code, d.specs, *hits)
	}
}

func TestValidation(t *testing.T) {
	for _, c := range []createRequest{
		{"", "n", "", 1, 2}, {"a/b/c", "n", "", 1, 2}, {"a/..", "n", "", 1, 2}, {"a?x", "n", "", 1, 2},
		{"a/b", "-rm", "", 1, 2}, {"a/b", "n", "x;y", 1, 2}, {"a/b", "n", "", 0, 2}, {"a/b", "n", "", 11, 2},
		{"a/b", "n", "", 1, 0.5}, {"a/b", "n", "", 1, 65},
	} {
		if c.validate() == nil {
			t.Errorf("accepté à tort : %+v", c)
		}
	}
}

func TestRemove(t *testing.T) {
	s, d, hits := setup(t)
	if w := do(s, "POST", "/api/runners/a/remove", "{}", "secret"); w.Code != 200 {
		t.Fatalf("suppression refusée : %s", w.Body)
	}
	if last := (*hits)[len(*hits)-1]; last != "DELETE /repos/me/repo/actions/runners/1" {
		t.Errorf("dernier appel : %s", last)
	}
	// Occupé ou inconnu : le conteneur ne doit pas être touché.
	for _, name := range []string{"b", "autre"} {
		if w := do(s, "POST", "/api/runners/"+name+"/remove", "{}", "secret"); w.Code != 400 {
			t.Errorf("%s : code %d", name, w.Code)
		}
	}
	if len(d.calls) != 1 || d.calls[0] != "remove a" {
		t.Errorf("actions : %v", d.calls)
	}
}

func TestListGroupsLocalAndExternal(t *testing.T) {
	s, d, _ := setup(t)
	d.items = d.items[:1] // « b » n'est plus un conteneur d'ici : il devient externe
	var out struct{ Groups []group }
	if err := json.Unmarshal(do(s, "GET", "/api/runners", "", "secret").Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Groups) != 1 || out.Groups[0].Target != "me/repo" {
		t.Fatalf("groupes inattendus : %+v", out.Groups)
	}
	g := out.Groups[0]
	if len(g.Local) != 1 || g.Local[0].Name != "a" || g.Local[0].GitHub != "online" {
		t.Errorf("runners du PC : %+v", g.Local)
	}
	if len(g.External) != 1 || g.External[0].Name != "b" || g.External[0].GitHub != "busy" {
		t.Errorf("runners externes : %+v", g.External)
	}
}

func TestStaysAliveWhileWindowOpen(t *testing.T) {
	s, _, _ := setup(t)
	later := time.Now().Add(time.Hour)
	ctx, closeWindow := context.WithCancel(context.Background())
	r := httptest.NewRequest("GET", "/api/alive", nil).WithContext(ctx)
	r.Host = "local"
	r.Header.Set("X-Token", "secret")
	finished := make(chan struct{})
	go func() { s.ServeHTTP(httptest.NewRecorder(), r); close(finished) }()
	for s.activity.done(later) {
		time.Sleep(time.Millisecond) // la requête n'est pas encore arrivée
	}
	closeWindow()
	<-finished
	if s.activity.done(time.Now()) {
		t.Error("arrêt sans délai : un rechargement de page couperait le programme")
	}
	if !s.activity.done(later) {
		t.Error("toujours actif après la fermeture de la fenêtre")
	}
}

func TestParseContainers(t *testing.T) {
	got := parseContainers("ci-1\trunning\tUp 2 minutes\tme/repo\tx,y\t3584\r\nci-2\texited\tExited (0)\torg\t\t\n")
	if len(got) != 2 || got[0].Labels != "x,y" || got[0].Memory != 3584 || got[1].Target != "org" || got[1].Labels != "" {
		t.Errorf("analyse incorrecte : %+v", got)
	}
}
