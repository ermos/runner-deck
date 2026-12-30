package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

const (
	runnerImage = "ghcr.io/actions/actions-runner:latest"
	labelTarget = "runner-deck.target"
	labelLabels = "runner-deck.labels"
)

// startScript enregistre le runner au premier démarrage seulement, et retire le
// jeton d'enregistrement de l'environnement avant d'exécuter des jobs.
const startScript = `set -e
cd /home/runner
if [ ! -f .runner ]; then
  set -- --unattended --replace --url "$RUNNER_URL" --token "$RUNNER_TOKEN" --name "$RUNNER_NAME"
  if [ -n "$RUNNER_LABELS" ]; then set -- "$@" --labels "$RUNNER_LABELS"; fi
  ./config.sh "$@"
fi
unset RUNNER_TOKEN RUNNER_URL RUNNER_NAME RUNNER_LABELS
exec ./run.sh`

type container struct {
	Name   string
	State  string
	Detail string
	Target string
	Labels string
}

type runnerSpec struct {
	Name, Target, Labels, Token string
}

type containers interface {
	list(ctx context.Context) ([]container, error)
	ensureImage(ctx context.Context) error
	run(ctx context.Context, s runnerSpec) error
	do(ctx context.Context, action, name string) error
	logs(ctx context.Context, name string) (string, error)
}

type dockerCLI struct{}

func docker(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := command(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err == nil {
		return string(out), nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return "", errors.New("Docker est introuvable")
	}
	msg := strings.TrimSpace(string(ee.Stderr))
	if strings.Contains(msg, "failed to connect") || strings.Contains(msg, "Cannot connect") {
		msg = "Docker ne répond pas : démarre Docker Desktop"
	}
	return "", errors.New(msg)
}

func (dockerCLI) list(ctx context.Context) ([]container, error) {
	format := strings.Join([]string{"{{.Names}}", "{{.State}}", "{{.Status}}",
		`{{.Label "` + labelTarget + `"}}`, `{{.Label "` + labelLabels + `"}}`}, "\t")
	out, err := docker(ctx, nil, "ps", "-a", "--filter", "label="+labelTarget, "--format", format)
	if err != nil {
		return nil, err
	}
	return parseContainers(out), nil
}

func parseContainers(out string) []container {
	var list []container
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) == 5 {
			list = append(list, container{f[0], f[1], f[2], f[3], f[4]})
		}
	}
	return list
}

func (dockerCLI) ensureImage(ctx context.Context) error {
	if _, err := docker(ctx, nil, "image", "inspect", runnerImage); err == nil {
		return nil
	}
	_, err := docker(ctx, nil, "pull", "-q", runnerImage)
	return err
}

func (dockerCLI) run(ctx context.Context, s runnerSpec) error {
	// « -e NOM » sans valeur : le jeton n'apparaît pas dans la ligne de commande.
	env := []string{
		"RUNNER_URL=https://github.com/" + s.Target,
		"RUNNER_TOKEN=" + s.Token,
		"RUNNER_NAME=" + s.Name,
		"RUNNER_LABELS=" + strings.TrimSuffix(pcLabel+","+s.Labels, ","),
	}
	_, err := docker(ctx, env, "run", "-d", "--name", s.Name, "--hostname", s.Name,
		"--restart", "unless-stopped",
		"--label", labelTarget+"="+s.Target, "--label", labelLabels+"="+s.Labels,
		"-e", "RUNNER_URL", "-e", "RUNNER_TOKEN", "-e", "RUNNER_NAME", "-e", "RUNNER_LABELS",
		"-e", "RUNNER_MANUALLY_TRAP_SIG=1", // arrêt propre sur « docker stop »
		"-e", "ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=0", // sinon les logs sont noyés dans le débogage
		runnerImage, "bash", "-c", startScript)
	return err
}

func (dockerCLI) do(ctx context.Context, action, name string) error {
	args := map[string][]string{
		"start":  {"start", name},
		"stop":   {"stop", name},
		"remove": {"rm", "-f", "-v", name},
	}[action]
	if args == nil {
		return errors.New("action inconnue")
	}
	_, err := docker(ctx, nil, args...)
	return err
}

func (dockerCLI) logs(ctx context.Context, name string) (string, error) {
	out, err := command(ctx, "docker", "logs", "--tail", "300", name).CombinedOutput()
	return string(out), err
}
