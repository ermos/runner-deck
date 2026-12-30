// runner-deck : petite interface graphique pour lancer des runners GitHub
// Actions self-hosted dans Docker et les rattacher à un dépôt ou une organisation.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"time"
)

const defaultAddr = "127.0.0.1:7878"

func main() {
	noWindow := flag.Bool("no-window", false, "ne pas ouvrir de fenêtre, seulement servir l'interface")
	flag.Parse()

	ln, err := net.Listen("tcp", defaultAddr)
	if err != nil {
		// Déjà lancé : on ouvre simplement une autre fenêtre dessus.
		if alreadyRunning() {
			if !*noWindow {
				openWindow("http://" + defaultAddr)
			}
			return
		}
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			log.Fatal(err)
		}
	}

	srv := newServer(ln.Addr().String(), randomHex(32), newGitHub(), dockerCLI{}, statePath())
	url := "http://" + ln.Addr().String()
	fmt.Println("runner-deck :", url)

	go func() { log.Fatal(http.Serve(ln, srv)) }()
	if *noWindow {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		srv.reserve.run(ctx)
		return
	}
	if !openWindow(url) {
		fmt.Println("Ni Edge ni Chrome trouvé, ouvre cette adresse dans ton navigateur.")
		srv.activity.begin() // pas de fenêtre à surveiller : tourne jusqu'à l'arrêt manuel
	}
	// Fenêtres fermées : on quitte. Les runners continuent dans Docker.
	// Si une fenêtre se rouvre pendant le nettoyage, on repart pour un tour.
	for !srv.activity.done(time.Now()) {
		ctx, stop := context.WithCancel(context.Background())
		go func() { srv.activity.wait(); stop() }()
		srv.reserve.run(ctx)
	}
}

func alreadyRunning() bool {
	c := http.Client{Timeout: 2 * time.Second}
	res, err := c.Get("http://" + defaultAddr + "/ping")
	if err != nil {
		return false
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64))
	return string(b) == "runner-deck"
}

// openWindow ouvre l'interface dans une fenêtre dédiée. Elle renvoie false si
// aucun navigateur compatible n'est trouvé.
func openWindow(url string) bool {
	browser := findBrowser()
	if browser == "" {
		return false
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return false
	}
	profile := filepath.Join(dir, "runner-deck", "window")
	cmd := exec.Command(browser, "--app="+url, "--user-data-dir="+profile,
		"--no-first-run", "--no-default-browser-check", "--window-size=1100,800")
	return cmd.Start() == nil
}

func findBrowser() string {
	if runtime.GOOS == "windows" {
		for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
			for _, rel := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
				p := filepath.Join(root, rel)
				if _, err := os.Stat(p); err == nil {
					return p
				}
			}
		}
		return ""
	}
	for _, name := range []string{"google-chrome", "chromium", "microsoft-edge"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
