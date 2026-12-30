package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeOrg simule une organisation : « app » lit la variable, « infra » non.
type fakeOrg struct {
	mu       sync.Mutex
	vars     map[string]bool
	labelled bool
	status   string
	failVars bool
	failDel  bool
}

func (f *fakeOrg) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	file := func(content string) {
		fmt.Fprintf(w, `{"content":%q}`, base64.StdEncoding.EncodeToString([]byte(content)))
	}
	switch key := r.Method + " " + r.URL.Path; {
	case key == "GET /orgs/org/repos":
		fmt.Fprint(w, `[{"full_name":"org/app"},{"full_name":"org/infra"},{"full_name":"org/empty"},{"full_name":"org/old","archived":true}]`)
	case key == "GET /repos/org/app/contents/.github/workflows", key == "GET /repos/org/infra/contents/.github/workflows":
		fmt.Fprint(w, `[{"name":"ci.yml","type":"file"}]`)
	case key == "GET /repos/org/app/contents/.github/workflows/ci.yml":
		file("runs-on: ${{ vars.RUNNER_DECK || 'self-hosted' }}")
	case key == "GET /repos/org/infra/contents/.github/workflows/ci.yml":
		file("runs-on: [self-hosted, vps]")
	case key == "GET /orgs/org/actions/runners":
		fmt.Fprintf(w, `{"runners":[{"id":1,"name":"pc","status":%q},{"id":2,"name":"vps","status":"online"}]}`, f.status)
	case key == "POST /orgs/org/actions/runners/1/labels":
		f.labelled = true
		fmt.Fprint(w, `{}`)
	case strings.HasPrefix(key, "POST /repos/") && !f.failVars:
		f.vars[strings.Split(r.URL.Path, "/")[3]] = true
		w.WriteHeader(http.StatusCreated)
	case strings.HasPrefix(key, "DELETE /repos/") && !f.failDel:
		delete(f.vars, strings.Split(r.URL.Path, "/")[3])
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(key, "POST"), strings.HasPrefix(key, "DELETE"):
		w.WriteHeader(http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setupReserve(t *testing.T) (*reserver, *fakeOrg, *fakeDocker) {
	t.Helper()
	f := &fakeOrg{vars: map[string]bool{}, status: "online"}
	api := httptest.NewServer(f)
	t.Cleanup(api.Close)
	gh := &gitHub{base: api.URL, http: api.Client(), token: func(context.Context) (string, error) { return "x", nil }}
	d := &fakeDocker{items: []container{{Name: "pc", State: "running", Target: "org"}}}
	return newReserver(gh, d, filepath.Join(t.TempDir(), "sub", "state.json")), f, d
}

func TestReserveOnlyReposUsingVariable(t *testing.T) {
	v, f, _ := setupReserve(t)
	ctx := context.Background()
	if err := v.set(ctx, "org", true); err != nil {
		t.Fatal(err)
	}
	if len(f.vars) != 1 || !f.vars["app"] || !f.labelled {
		t.Errorf("variables %v, label %v", f.vars, f.labelled)
	}
	if err := v.set(ctx, "org", false); err != nil || len(f.vars) != 0 || len(v.all()) != 0 {
		t.Errorf("mal nettoyé : %v %v %v", err, f.vars, v.all())
	}
}

func TestReserveFollowsLocalRunners(t *testing.T) {
	v, f, d := setupReserve(t)
	ctx := context.Background()
	if err := v.set(ctx, "org", true); err != nil {
		t.Fatal(err)
	}
	d.items[0].State = "exited"
	v.tick(ctx)
	if len(f.vars) != 0 {
		t.Error("PC arrêté mais jobs toujours réservés : ils resteraient bloqués")
	}
	d.items[0].State = "running"
	v.tick(ctx)
	if !f.vars["app"] {
		t.Error("réservation non reprise au retour du runner")
	}
}

func TestReserveRefusedWithoutReadyRunner(t *testing.T) {
	v, f, _ := setupReserve(t)
	f.status = "offline"
	if err := v.set(context.Background(), "org", true); err == nil || len(f.vars) != 0 || len(v.all()) != 0 {
		t.Errorf("accepté à tort : %v %v", f.vars, v.all())
	}
}

func TestReserveRollsBackOnError(t *testing.T) {
	v, f, _ := setupReserve(t)
	f.failVars = true
	if err := v.set(context.Background(), "org", true); err == nil || len(v.all()) != 0 {
		t.Errorf("erreur perdue ou état incohérent : %v", v.all())
	}
}

func TestReserveReleasedOnExitAndResumed(t *testing.T) {
	v, f, d := setupReserve(t)
	ctx, stop := context.WithCancel(context.Background())
	if err := v.set(ctx, "org", true); err != nil {
		t.Fatal(err)
	}
	stop()
	v.run(ctx)
	if len(f.vars) != 0 {
		t.Error("variable laissée après la fermeture")
	}
	again := newReserver(v.gh, d, v.path)
	again.tick(context.Background())
	if !f.vars["app"] {
		t.Error("réservation oubliée au relancement")
	}
}

func TestCrashIsCleanedUpNextTime(t *testing.T) {
	v, f, d := setupReserve(t)
	ctx := context.Background()
	if err := v.set(ctx, "org", true); err != nil {
		t.Fatal(err)
	}
	// Nettoyage impossible : la réservation doit rester connue comme active.
	f.failDel = true
	if err := v.set(ctx, "org", false); err == nil || !v.all()["org"].Active {
		t.Fatal("échec du nettoyage passé sous silence")
	}
	f.failDel = false
	d.items = nil // après un redémarrage, plus aucun runner local
	again := newReserver(v.gh, d, v.path)
	again.tick(ctx)
	if len(f.vars) != 0 {
		t.Error("variable orpheline après un plantage")
	}
}
