package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	// Image avec Docker, buildx et les outils courants : l'image officielle n'a
	// pas de démon Docker, donc ni « services: » ni « docker build ».
	runnerImage = "myoung34/github-runner:latest"
	labelTarget = "runner-deck.target"
	labelLabels = "runner-deck.labels"
	labelMemory = "runner-deck.memory" // en Mio
)

// startScript démarre un Docker propre au runner, l'enregistre au premier
// démarrage seulement, et retire le jeton d'enregistrement de l'environnement
// avant d'exécuter des jobs.
const startScript = `set -e
# cgroup v2 : sans cela, les conteneurs des jobs ne peuvent pas avoir de limites.
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
  mkdir -p /sys/fs/cgroup/init
  xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true
  sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control || true
fi
rm -f /var/run/docker.pid /var/run/docker/containerd/containerd.pid
env -u RUNNER_TOKEN dockerd > /var/log/dockerd.log 2>&1 &
for i in $(seq 60); do docker info > /dev/null 2>&1 && break; sleep 1; done
docker info > /dev/null 2>&1 || { echo "Docker n'a pas démarré dans le runner :"; tail -n 30 /var/log/dockerd.log; exit 1; }
cd /actions-runner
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
	Memory int // en Mio, 0 si inconnue
}

type runnerSpec struct {
	Name, Target, Labels, Token string
	Memory                      int // en Mio
}

type containers interface {
	list(ctx context.Context) ([]container, error)
	ensureImage(ctx context.Context) error
	memory(ctx context.Context) (int, error) // RAM totale de Docker, en Mio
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
		`{{.Label "` + labelTarget + `"}}`, `{{.Label "` + labelLabels + `"}}`, `{{.Label "` + labelMemory + `"}}`}, "\t")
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
		if len(f) == 6 {
			mem, _ := strconv.Atoi(f[5])
			list = append(list, container{f[0], f[1], f[2], f[3], f[4], mem})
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

func (dockerCLI) memory(ctx context.Context) (int, error) {
	out, err := docker(ctx, nil, "info", "--format", "{{.MemTotal}}")
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return int(n >> 20), err
}

func (dockerCLI) run(ctx context.Context, s runnerSpec) error {
	// « -e NOM » sans valeur : le jeton n'apparaît pas dans la ligne de commande.
	env := []string{
		"RUNNER_URL=https://github.com/" + s.Target,
		"RUNNER_TOKEN=" + s.Token,
		"RUNNER_NAME=" + s.Name,
		"RUNNER_LABELS=" + strings.TrimSuffix(pcLabel+","+s.Labels, ","),
	}
	mem := strconv.Itoa(s.Memory)
	_, err := docker(ctx, env, "run", "-d", "--name", s.Name, "--hostname", s.Name,
		"--restart", "unless-stopped",
		"--label", labelTarget+"="+s.Target, "--label", labelLabels+"="+s.Labels, "--label", labelMemory+"="+mem,
		// Le Docker du runner exige --privileged. Il est distinct de celui du PC :
		// les jobs ne voient pas tes autres conteneurs.
		"--privileged", "-v", "/var/lib/docker",
		"--memory", mem+"m", "--memory-swap", mem+"m",
		"-e", "RUNNER_ALLOW_RUNASROOT=1",
		"-e", "RUNNER_URL", "-e", "RUNNER_TOKEN", "-e", "RUNNER_NAME", "-e", "RUNNER_LABELS",
		"-e", "RUNNER_MANUALLY_TRAP_SIG=1", // arrêt propre sur « docker stop »
		"--entrypoint", "bash", runnerImage, "-c", startScript)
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
